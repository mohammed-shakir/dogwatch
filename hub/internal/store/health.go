package store

import (
	"context"
	"database/sql"
	"time"
)

// HealthSample is one minute's reading: the host's when CameraID is 0,
// otherwise one camera's. Nil means not known.
type HealthSample struct {
	At       time.Time
	CameraID int64

	CPUPct     *float64
	TempC      *float64
	MemAvailMB *int64
	DiskFreeMB *int64
	DBMB       *int64
	RawMB      *int64

	CameraFPS  *float64
	DetectFPS  *float64
	SkippedFPS *float64
	Status     string // online, offline, disabled, or empty
}

// AddHealthSamples stores one minute's samples in one transaction.
func (s *Store) AddHealthSamples(ctx context.Context, samples []HealthSample) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, h := range samples {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO health_sample (at, camera_id, cpu_pct, temp_c, mem_avail_mb, disk_free_mb, db_mb, raw_mb,
				camera_fps, detect_fps, skipped_fps, status)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			h.At.UnixMilli(), sql.NullInt64{Int64: h.CameraID, Valid: h.CameraID != 0},
			h.CPUPct, h.TempC, h.MemAvailMB, h.DiskFreeMB, h.DBMB, h.RawMB,
			h.CameraFPS, h.DetectFPS, h.SkippedFPS, sql.NullString{String: h.Status, Valid: h.Status != ""}); err != nil {
			return err
		}
	}
	return tx.Commit()
}
