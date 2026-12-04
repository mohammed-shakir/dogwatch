package app

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"dogwatch/hub/internal/store"
)

// The nightly backup runs at the first hourly check from this local hour on.
const backupHour = 3

type jobs struct {
	st       *store.Store
	now      func() time.Time
	diskWarn bool
	dbOver   bool
}

// run does the housekeeping at start and then hourly: the nightly backup,
// retention, and the size caps.
func (j *jobs) run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		j.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (j *jobs) tick(ctx context.Context) {
	now := j.now()
	last, err := j.st.LastBackupDay()
	if err != nil {
		slog.Error("backup check failed", "err", err)
	} else if backupDue(now, last) {
		if path, err := j.st.Backup(ctx, now); err != nil {
			slog.Error("backup failed", "err", err)
			j.event(ctx, now, "backup_failed", err.Error())
		} else {
			j.event(ctx, now, "backup", filepath.Base(path))
		}
	}

	rep, err := j.st.Retain(ctx, now)
	if err != nil {
		slog.Error("retention failed", "err", err)
		j.event(ctx, now, "retention_failed", err.Error())
		return
	}
	if len(rep.RawRemoved) > 0 || len(rep.BackupsRemoved) > 0 || rep.SessionsPurged > 0 || rep.RowsDeleted > 0 {
		j.event(ctx, now, "retention", fmt.Sprintf("raw files %d, backups %d, sessions %d, rows %d",
			len(rep.RawRemoved), len(rep.BackupsRemoved), rep.SessionsPurged, rep.RowsDeleted))
	}
	if rep.DiskWarn != j.diskWarn {
		kind := map[bool]string{true: "disk_warn", false: "disk_ok"}[rep.DiskWarn]
		j.event(ctx, now, kind, fmt.Sprintf("%.0f%% used", rep.Usage.DiskUsedPct()))
		j.diskWarn = rep.DiskWarn
	}
	if rep.DBOverCap != j.dbOver {
		kind := map[bool]string{true: "db_over_cap", false: "db_under_cap"}[rep.DBOverCap]
		j.event(ctx, now, kind, fmt.Sprintf("%d MB", rep.Usage.DBBytes>>20))
		j.dbOver = rep.DBOverCap
	}
}

func (j *jobs) event(ctx context.Context, at time.Time, kind, detail string) {
	if err := j.st.AddSystemEvent(ctx, at, kind, detail); err != nil {
		slog.Error("recording a system event failed", "err", err)
	}
}

// backupDue reports whether tonight's backup is still to do, given the local
// date of the newest one.
func backupDue(now time.Time, lastDay string) bool {
	local := now.In(time.Local)
	return local.Hour() >= backupHour && lastDay != local.Format(time.DateOnly)
}
