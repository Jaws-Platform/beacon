package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// releaseSchema is the version of beacon_release that this build reads.
const releaseSchema = 1

// VerifyReleases checks that the PostgreSQL image added the release schema,
// in a version this build reads, and that this role cannot rewrite history.
func (s *Store) VerifyReleases(ctx context.Context) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('beacon_release.migration') IS NOT NULL`).Scan(&exists); err != nil {
		return safe(err)
	}
	if !exists {
		return errors.New("The database has no beacon_release schema. Start it with the PostgreSQL image of this release")
	}
	var version int
	var createObjects, changeHistory bool
	err := s.pool.QueryRow(ctx, `
		SELECT version, has_schema_privilege('beacon_release', 'CREATE'),
		       has_table_privilege('beacon_release.events', 'UPDATE,DELETE,TRUNCATE')
		FROM beacon_release.migration`).Scan(&version, &createObjects, &changeHistory)
	if err != nil {
		return safe(err)
	}
	if version != releaseSchema {
		return fmt.Errorf("This build reads beacon_release version %d, and the database has version %d", releaseSchema, version)
	}
	if createObjects || changeHistory {
		return errors.New("Private Beacon requires the restricted PostgreSQL runtime role")
	}
	return nil
}

func scanRelease(row pgx.Row) (s release.State, err error) {
	var record []byte
	if err = row.Scan(&record); err != nil {
		return s, err
	}
	return s, json.Unmarshal(record, &s)
}

// maybe turns a missing row into nil.
func maybe(s release.State, err error) (*release.State, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (t tx) Release(ctx context.Context, project, id string, lock bool) (release.State, error) {
	query := `SELECT record FROM beacon_release.releases WHERE project = $1 AND release_id = $2`
	if lock {
		query += ` FOR UPDATE`
	}
	s, err := scanRelease(t.QueryRow(ctx, query, project, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, operation.ErrNotFound("operation_not_found")
	}
	return s, err
}

func (t tx) ReleaseByRequest(ctx context.Context, project, requestID string) (*release.State, error) {
	return maybe(scanRelease(t.QueryRow(ctx, `SELECT record FROM beacon_release.releases
		WHERE project = $1 AND request_id = $2`, project, requestID)))
}

func (t tx) OpenRelease(ctx context.Context, project, deployment string) (*release.State, error) {
	return maybe(scanRelease(t.QueryRow(ctx, `SELECT record FROM beacon_release.releases
		WHERE project = $1 AND deployment = $2 AND status IN ('running', 'waiting', 'held') FOR UPDATE`, project, deployment)))
}

func (t tx) OpenReleases(ctx context.Context) ([]release.State, error) {
	return t.releases(ctx, `SELECT record FROM beacon_release.releases
		WHERE status IN ('running', 'waiting', 'held') ORDER BY project, deployment FOR UPDATE`)
}

func (t tx) Releases(ctx context.Context, project string) ([]release.State, error) {
	return t.releases(ctx, `SELECT record FROM beacon_release.releases WHERE project = $1
		ORDER BY created_at DESC, release_id DESC LIMIT 50`, project)
}

func (t tx) releases(ctx context.Context, query string, args ...any) ([]release.State, error) {
	rows, err := t.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (release.State, error) { return scanRelease(row) })
}

func (t tx) InsertRelease(ctx context.Context, s release.State) (bool, error) {
	record, err := json.Marshal(s)
	if err != nil {
		return false, err
	}
	tag, err := t.Exec(ctx, `
		INSERT INTO beacon_release.releases (project, release_id, deployment, request_id, status, due, record, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8) ON CONFLICT (project, request_id) DO NOTHING`,
		s.Project, s.ID, s.Deployment, s.RequestID, string(s.Status), null(s.Due), string(record), s.CreatedAt)
	return err == nil && tag.RowsAffected() == 1, err
}

func (t tx) SaveRelease(ctx context.Context, s release.State) error {
	record, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = t.Exec(ctx, `UPDATE beacon_release.releases SET status = $3, due = $4, record = $5::jsonb
		WHERE project = $1 AND release_id = $2`, s.Project, s.ID, string(s.Status), null(s.Due), string(record))
	return err
}

func (t tx) AppendReleaseEvents(ctx context.Context, s release.State, at time.Time, events ...release.Event) error {
	for _, event := range events {
		detail, err := json.Marshal(event.Detail)
		if err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `INSERT INTO beacon_release.events (project, release_id, type, detail, created_at)
			VALUES ($1, $2, $3, $4::jsonb, $5)`, s.Project, s.ID, event.Type, string(detail), at); err != nil {
			return err
		}
	}
	return nil
}

func (t tx) ReleaseEvents(ctx context.Context, project, id string) ([]control.StoredEvent, error) {
	return t.events(ctx, `SELECT sequence, type, detail::text, created_at FROM beacon_release.events
		WHERE project = $1 AND release_id = $2 ORDER BY sequence`, project, id)
}

func (t tx) DueReleases(ctx context.Context, project, deployment string, now time.Time) ([]string, error) {
	rows, err := t.Query(ctx, `SELECT release_id::text FROM beacon_release.releases
		WHERE project = $1 AND deployment = $2 AND due <= $3 ORDER BY due LIMIT 50`, project, deployment, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (t tx) LastGood(ctx context.Context, project, deployment, stage string) (image string, err error) {
	err = t.QueryRow(ctx, `SELECT image FROM beacon_release.last_good
		WHERE project = $1 AND deployment = $2 AND stage = $3`, project, deployment, stage).Scan(&image)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return image, err
}

func (t tx) SetLastGood(ctx context.Context, s release.State, stage string, at time.Time) error {
	_, err := t.Exec(ctx, `
		INSERT INTO beacon_release.last_good (project, deployment, stage, image, release_id, passed_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (project, deployment, stage) DO UPDATE
		SET image = excluded.image, release_id = excluded.release_id, passed_at = excluded.passed_at`,
		s.Project, s.Deployment, stage, s.Image, s.ID, at)
	return err
}
