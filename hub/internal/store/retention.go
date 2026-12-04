package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	day = 24 * time.Hour
	// Expired and revoked login sessions are kept this long, for the Settings page.
	sessionKeep = 30 * day
)

// Health samples and system events are never rolled up; they go after
// detail_keep_days, or sooner when the database is over its cap.
var plainDetail = []struct{ table, col string }{
	{"health_sample", "at"},
	{"system_event", "at"},
}

// These go only once rollup_hour covers them (M8). Alerts first, so their
// deliveries go with them and deleting events doesn't have to clear links.
var rolledDetail = []struct{ table, col string }{
	{"alert", "decided_at"},
	{"state_period", "ended_at"},
	{"sound_episode", "ended_at"},
	{"camera_outage", "ended_at"},
	{"event", "ended_at"},
}

type Usage struct {
	DBBytes, RawBytes, BackupBytes int64
	DiskTotal, DiskAvail           uint64 // the filesystem holding the data directory
}

// DiskUsedPct is the filesystem's use as df shows it.
func (u Usage) DiskUsedPct() float64 {
	if u.DiskTotal == 0 {
		return 0
	}
	return 100 * float64(u.DiskTotal-u.DiskAvail) / float64(u.DiskTotal)
}

type RetentionReport struct {
	RawRemoved     []string
	BackupsRemoved []string
	SessionsPurged int64
	RowsDeleted    int64
	DBOverCap      bool // over db_max_mb with nothing left that may be deleted
	DiskWarn       bool // the encrypted container is at least disk_warn_pct full
	Usage          Usage
}

// Retain applies retention and the size caps.
func (s *Store) Retain(ctx context.Context, now time.Time) (RetentionReport, error) {
	var rep RetentionReport
	set, err := s.Settings(ctx)
	if err != nil {
		return rep, err
	}
	if rep.RawRemoved, err = s.Raw.Prune(now, int(set.Get("raw_keep_days")), set.Get("raw_max_mb")<<20); err != nil {
		return rep, err
	}
	if rep.BackupsRemoved, err = s.PruneBackups(int(set.Get("backup_nights"))); err != nil {
		return rep, err
	}
	res, err := s.w.ExecContext(ctx,
		"DELETE FROM login_session WHERE coalesce(revoked_at, expires_at) < ?", now.Add(-sessionKeep).UnixMilli())
	if err != nil {
		return rep, err
	}
	rep.SessionsPurged, _ = res.RowsAffected()

	rolledUntil, err := s.rolledUpUntil(ctx)
	if err != nil {
		return rep, err
	}
	horizon := now.AddDate(0, 0, -int(set.Get("detail_keep_days"))).UnixMilli()
	if rep.RowsDeleted, err = s.deleteDetail(ctx, horizon, min(horizon, rolledUntil)); err != nil {
		return rep, err
	}
	n, over, err := s.enforceDBCap(ctx, set.Get("db_max_mb")<<20, rolledUntil)
	rep.RowsDeleted += n
	rep.DBOverCap = over
	if err != nil {
		return rep, err
	}
	if rep.RowsDeleted > 0 || rep.SessionsPurged > 0 {
		if _, err := s.w.ExecContext(ctx, "PRAGMA incremental_vacuum"); err != nil {
			return rep, err
		}
	}
	if rep.Usage, err = s.Usage(ctx); err != nil {
		return rep, err
	}
	rep.DiskWarn = rep.Usage.DiskUsedPct() >= float64(set.Get("disk_warn_pct"))
	return rep, nil
}

// rolledUpUntil is the end of the newest rolled-up hour, or 0 if there is none.
func (s *Store) rolledUpUntil(ctx context.Context) (int64, error) {
	var hour sql.NullInt64
	if err := s.w.QueryRowContext(ctx, "SELECT max(hour) FROM rollup_hour").Scan(&hour); err != nil {
		return 0, err
	}
	if !hour.Valid {
		return 0, nil
	}
	return hour.Int64 + time.Hour.Milliseconds(), nil
}

// deleteDetail deletes plain detail older than plainBefore and rolled-up
// detail that ended before rolledBefore. Open records have no end and stay.
func (s *Store) deleteDetail(ctx context.Context, plainBefore, rolledBefore int64) (int64, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	del := func(table, col string, before int64) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+col+" < ?", before)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		total += n
		return nil
	}
	for _, t := range plainDetail {
		if err := del(t.table, t.col, plainBefore); err != nil {
			return 0, err
		}
	}
	for _, t := range rolledDetail {
		if err := del(t.table, t.col, rolledBefore); err != nil {
			return 0, err
		}
	}
	return total, tx.Commit()
}

// enforceDBCap deletes the oldest deletable day at a time until the database
// fits in capBytes. over reports that it still doesn't, with nothing left
// that may go.
func (s *Store) enforceDBCap(ctx context.Context, capBytes, rolledUntil int64) (deleted int64, over bool, err error) {
	for {
		used, err := s.usedBytes(ctx)
		if err != nil || used <= capBytes {
			return deleted, false, err
		}
		oldest, ok, err := s.oldestDeletable(ctx, rolledUntil)
		if err != nil || !ok {
			return deleted, err == nil, err
		}
		cut := oldest + day.Milliseconds()
		n, err := s.deleteDetail(ctx, cut, min(cut, rolledUntil))
		deleted += n
		if err != nil || n == 0 {
			return deleted, err == nil, err
		}
	}
}

func (s *Store) oldestDeletable(ctx context.Context, rolledUntil int64) (int64, bool, error) {
	q := ""
	for _, t := range plainDetail {
		q += "SELECT min(" + t.col + ") AS t FROM " + t.table + " UNION ALL "
	}
	for _, t := range rolledDetail {
		q += "SELECT min(" + t.col + ") FROM " + t.table + " WHERE " + t.col + " < :r UNION ALL "
	}
	q = "SELECT min(t) FROM (" + q[:len(q)-len(" UNION ALL ")] + ")"
	var oldest sql.NullInt64
	err := s.w.QueryRowContext(ctx, q, sql.Named("r", rolledUntil)).Scan(&oldest)
	return oldest.Int64, oldest.Valid, err
}

// usedBytes counts the pages in use, so deletions show before the file shrinks.
func (s *Store) usedBytes(ctx context.Context) (int64, error) {
	var pages, free, size int64
	err := s.w.QueryRowContext(ctx,
		"SELECT p.page_count, f.freelist_count, s.page_size FROM pragma_page_count() p, pragma_freelist_count() f, pragma_page_size() s").
		Scan(&pages, &free, &size)
	return (pages - free) * size, err
}

func (s *Store) Usage(ctx context.Context) (Usage, error) {
	var u Usage
	path := filepath.Join(s.dir, dbName)
	u.DBBytes = fileSize(path) + fileSize(path+"-wal")
	var err error
	if u.RawBytes, err = s.Raw.Size(); err != nil {
		return u, err
	}
	entries, err := os.ReadDir(s.backupDir())
	if err != nil {
		return u, err
	}
	for _, e := range entries {
		u.BackupBytes += fileSize(filepath.Join(s.backupDir(), e.Name()))
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &st); err != nil {
		return u, err
	}
	bsize := uint64(st.Bsize)
	// As df counts: used is total minus free, and the total excludes root's reserve.
	used := (st.Blocks - st.Bfree) * bsize
	u.DiskAvail = st.Bavail * bsize
	u.DiskTotal = used + u.DiskAvail
	return u, nil
}
