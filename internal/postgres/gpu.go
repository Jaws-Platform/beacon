package postgres

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
	"github.com/Jaws-Platform/contract/gpu"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed schema/gpu.sql
var gpuSchema string

// OpenGPU retains a dedicated connection as a single-controller fence.
// A process that loses this session must re-acquire ownership on restart.
type GPUStore struct {
	*Store
	owner int32
}

func (s *Store) OpenGPU(ctx context.Context, bootstrap bool) (*GPUStore, func(), error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	closeOwner := func() { _ = conn.Hijack().Close(context.Background()) }
	var won bool
	var pid int32
	if err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(71421, 1), pg_backend_pid()").Scan(&won, &pid); err != nil || !won {
		closeOwner()
		return nil, nil, errors.New("GPU controller ownership unavailable")
	}
	if bootstrap {
		if _, err = conn.Exec(ctx, gpuSchema); err != nil {
			closeOwner()
			return nil, nil, err
		}
	}
	var version int
	if err = conn.QueryRow(ctx, "SELECT version FROM beacon_gpu.migration WHERE singleton").Scan(&version); err != nil || version != 1 {
		closeOwner()
		return nil, nil, errors.New("missing or unsupported GPU database migration")
	}
	return &GPUStore{s, pid}, closeOwner, nil
}

type gpuTx struct {
	ctx     context.Context
	tx      pgx.Tx
	project string
}

func (s *GPUStore) ProjectGPU(ctx context.Context, project string, fn func(control.GPUTransaction) error) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(71422,hashtext($1))", project); err != nil {
			return err
		}
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND classid=71421 AND objid=1 AND pid=$1 AND granted)`, s.owner).Scan(&owned); err != nil || !owned {
			return errors.New("GPU writer fence lost")
		}
		return fn(gpuTx{ctx, tx, project})
	})
	var server *pgconn.PgError
	if errors.As(err, &server) && server.Code == "23505" {
		return operation.ErrConflict("gpu_identity_conflict")
	}
	return safe(err)
}

func (t gpuTx) Next() (int64, error) {
	var n int64
	err := t.tx.QueryRow(t.ctx, "SELECT nextval('beacon_gpu.queue')").Scan(&n)
	return n, err
}

func readGPU[T any](row pgx.Row) (*T, error) {
	var b []byte
	if err := row.Scan(&b); errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var item T
	if err := gpu.Decode(b, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

func (t gpuTx) ByID(id string) (*control.GPURecord, error) {
	return readGPU[control.GPURecord](t.tx.QueryRow(t.ctx, "SELECT projection FROM beacon_gpu.current WHERE project=$1 AND id::text=$2", t.project, id))
}

func (t gpuTx) ByRequest(request string) (*control.GPURecord, error) {
	return readGPU[control.GPURecord](t.tx.QueryRow(t.ctx, `SELECT projection FROM beacon_gpu.current c JOIN beacon_gpu.admissions a USING(id,project) WHERE project=$1 AND a.request=$2`, t.project, request))
}

func (t gpuTx) Proof(scope string) (*gpu.Pass, error) {
	return readGPU[gpu.Pass](t.tx.QueryRow(t.ctx, `SELECT evidence FROM beacon_gpu.passes WHERE project=$1 AND scope=$2 ORDER BY accepted DESC LIMIT 1`, t.project, scope))
}

func (t gpuTx) Approval(request string) (*gpu.Approval, error) {
	return readGPU[gpu.Approval](t.tx.QueryRow(t.ctx, "SELECT evidence FROM beacon_gpu.approvals WHERE project=$1 AND request=$2", t.project, request))
}

func (t gpuTx) Approve(a gpu.Approval) error {
	_, err := t.tx.Exec(t.ctx, "INSERT INTO beacon_gpu.approvals VALUES($1,$2,$3,$4)", t.project, a.Submission.Request, a.Grant.Decision.ID, gpu.Bytes(a))
	return err
}

func collectGPU[T any](rows pgx.Rows, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (T, error) {
		var v T
		var b []byte
		if err := row.Scan(&b); err != nil {
			return v, err
		}
		return v, gpu.Decode(b, &v)
	})
}

func (t gpuTx) Active() ([]control.GPURecord, error) {
	return collectGPU[control.GPURecord](t.tx.Query(t.ctx, "SELECT projection FROM beacon_gpu.current WHERE project=$1 AND due IS NOT NULL ORDER BY fifo", t.project))
}

func (t gpuTx) History(id string, after int64) ([]gpu.Event, error) {
	return collectGPU[gpu.Event](t.tx.Query(t.ctx, `SELECT event FROM beacon_gpu.history h JOIN beacon_gpu.admissions a USING(id) WHERE a.project=$1 AND h.id=$2 AND version>$3 ORDER BY version LIMIT 100`, t.project, id, after))
}

func (t gpuTx) Save(r *control.GPURecord, e gpu.Event, detail any, due *int64) error {
	id := r.Receipt.ID
	version := r.Version
	exec := func(q string, args ...any) error {
		tag, err := t.tx.Exec(t.ctx, q, args...)
		if err == nil && tag.RowsAffected() != 1 {
			return operation.ErrConflict("gpu_version_conflict")
		}
		return err
	}
	if version == 1 {
		if err := exec("INSERT INTO beacon_gpu.admissions VALUES($1,$2,$3,$4)", id, t.project, r.Receipt.Request, gpu.Bytes(r.Receipt)); err != nil {
			return err
		}
		if err := exec("INSERT INTO beacon_gpu.current VALUES($1,$2,$3,$4,$5,$6,$7)", id, t.project, int64(r.State.QueueOrder), version, r.State.Slot, due, gpu.Bytes(r)); err != nil {
			return err
		}
	} else if err := exec(`UPDATE beacon_gpu.current SET fifo=$3,version=$4,slot=$5,due=$6,projection=$7 WHERE id=$1 AND project=$2 AND version=$8`, id, t.project, int64(r.State.QueueOrder), version, r.State.Slot, due, gpu.Bytes(r), version-1); err != nil {
		return err
	}
	if claim, ok := detail.(gpu.Claim); ok && claim.Action == "send" {
		launch := r.Receipt.Launch(r.Attempt)
		if err := exec("INSERT INTO beacon_gpu.attempts VALUES($1,$2,$3,$4)", id, r.State.Attempt, launch.Correlation, gpu.Bytes(launch)); err != nil {
			return err
		}
	}
	if r.Proof != nil {
		if err := exec("INSERT INTO beacon_gpu.passes VALUES($1,$2,$3,$4,$5)", id, t.project, r.Proof.Scope, int64(r.State.QueueOrder), gpu.Bytes(r.Proof)); err != nil {
			return err
		}
	}
	record := gpu.Bytes(struct {
		Event  gpu.Event
		Detail any
	}{e, detail})
	if err := exec("INSERT INTO beacon_gpu.history VALUES($1,$2,$3,$4)", id, version, gpu.Bytes(e), record); err != nil {
		return err
	}
	return exec("INSERT INTO beacon_gpu.outbox VALUES($1,$2)", id, version)
}

// ArchiveGPU uses an independent conditional write keyed by (id,version).
// Deletion acknowledges only the outbox entry. History remains append-only.
func (s *GPUStore) ArchiveGPU(ctx context.Context, id string, put control.GPUArchive) error {
	for {
		var n int64
		var b []byte
		err := s.pool.QueryRow(ctx, `SELECT version,evidence FROM beacon_gpu.outbox JOIN beacon_gpu.history USING(id,version) WHERE id=$1 ORDER BY version LIMIT 1`, id).Scan(&n, &b)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if put == nil {
			return fmt.Errorf("missing GPU archive")
		}
		if err = put(ctx, id, n, b); err != nil {
			return err
		}
		if _, err = s.pool.Exec(ctx, "DELETE FROM beacon_gpu.outbox WHERE id=$1 AND version=$2", id, n); err != nil {
			return err
		}
	}
}

func (s *GPUStore) DueGPU(ctx context.Context, now time.Time, archive control.GPUArchive) ([]scheduler.Wake, error) {
	rows, err := s.pool.Query(ctx, `SELECT project,id::text,(due<=$1) IS TRUE,slot FROM beacon_gpu.current c
 WHERE due<=$1 OR EXISTS(SELECT FROM beacon_gpu.outbox o WHERE o.id=c.id)
 ORDER BY slot DESC,due,fifo`, now.Unix())
	if err != nil {
		return nil, err
	}
	type item struct {
		Project, ID string
		Due, Slot   bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[item])
	if err != nil {
		return nil, err
	}
	var wakes []scheduler.Wake
	for _, v := range list {
		// A stalled archive cannot prevent reconciliation or cancellation.
		// Sending requires successful archival at claim AND confirmation.
		if err := s.ArchiveGPU(ctx, v.ID, archive); err != nil && !v.Slot {
			continue
		}
		if v.Due {
			wakes = append(wakes, scheduler.Wake{Project: v.Project, OperationID: v.ID})
		}
	}
	return wakes, nil
}

// CheckGPUHistory runs under exclusive installation ownership, before the
// scheduler or API can write. Check both directions. An unflushed outbox
// record may be absent, but a delivered event must match byte for byte.
func (s *GPUStore) CheckGPUHistory(ctx context.Context, journal gpu.HistoryJournal) (bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT h.id::text,h.version,h.evidence,o.id IS NOT NULL,c.version
		FROM beacon_gpu.history h LEFT JOIN beacon_gpu.outbox o USING(id,version)
		LEFT JOIN beacon_gpu.current c ON c.id=h.id ORDER BY h.id,h.version`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var last string
	var n, current, expected int64
	for rows.Next() {
		var id string
		var version, head int64
		var pending bool
		var raw []byte
		if err = rows.Scan(&id, &version, &raw, &pending, &head); err != nil {
			return false, err
		}
		if id != last {
			if current != expected {
				return false, nil
			}
			last, current, expected = id, 0, head
		}
		current++
		if version != current {
			return false, nil
		}
		existing, err := journal.Read(gpu.ArchiveKey(id, version))
		if errors.Is(err, fs.ErrNotExist) {
			if pending {
				continue
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(raw, existing) {
			return false, nil
		}
		n++
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	total, err := journal.ArchiveCount()
	return current == expected && total == n, err
}
