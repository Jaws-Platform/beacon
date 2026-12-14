package postgres_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/release"
	"github.com/Jaws-Platform/beacon/internal/testkit"
)

func openAs(t *testing.T, url string) *postgres.Store {
	t.Helper()
	dsn, err := postgres.DSN(url)
	if err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

var began = time.Date(2026, 12, 14, 9, 0, 0, 123000, time.UTC)

func record(id, request, deployment string, status release.Status) release.State {
	return release.State{Schema: 1, Project: "weather", Deployment: deployment, ID: id, RequestID: request, Image: "sha256:" + strings.Repeat("b", 64),
		Status: status, Step: release.Prepare, Stages: []release.Stage{{Name: "dev", DeploySeconds: 600}}, Due: began, CreatedAt: began}
}

func TestReleasesAreStoredWhole(t *testing.T) {
	store := openAs(t, testkit.Managed(t).RuntimeURL)
	ctx := context.Background()
	if err := store.VerifyReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyManaged(ctx); err != nil {
		t.Fatalf("the release schema broke the managed check: %v", err)
	}
	one := record(testkit.UUID(), "ci-1", "release", release.Running)
	err := store.Write(ctx, func(tx control.Tx) error {
		created, err := tx.InsertRelease(ctx, one)
		if err != nil || !created {
			t.Fatalf("created %v: %v", created, err)
		}
		if created, err = tx.InsertRelease(ctx, record(testkit.UUID(), "ci-1", "other", release.Running)); err != nil || created {
			t.Fatalf("a repeated request was created: %v %v", created, err)
		}
		return tx.AppendReleaseEvents(ctx, one, began, release.Event{Type: "admitted", Detail: map[string]any{"stage": "dev"}}, release.Event{Type: "held", Detail: map[string]any{}})
	})
	if err != nil {
		t.Fatal(err)
	}
	one.Status, one.Step, one.Due = release.Waiting, release.AwaitApproval, time.Time{}
	if err := store.Write(ctx, func(tx control.Tx) error { return tx.SaveRelease(ctx, one) }); err != nil {
		t.Fatal(err)
	}
	err = store.Write(ctx, func(tx control.Tx) error {
		byID, err := tx.Release(ctx, "weather", one.ID, false)
		if err != nil || !reflect.DeepEqual(byID, one) {
			t.Errorf("by ID: %+v %v", byID, err)
		}
		byRequest, err := tx.ReleaseByRequest(ctx, "weather", "ci-1")
		if err != nil || byRequest == nil || byRequest.ID != one.ID {
			t.Errorf("by request: %+v %v", byRequest, err)
		}
		open, err := tx.OpenRelease(ctx, "weather", "release")
		if err != nil || open == nil || open.ID != one.ID {
			t.Errorf("open: %+v %v", open, err)
		}
		if none, err := tx.OpenRelease(ctx, "weather", "other"); err != nil || none != nil {
			t.Errorf("open in another deployment: %+v %v", none, err)
		}
		if _, err := tx.Release(ctx, "other", one.ID, false); err == nil || err.Error() != "operation_not_found" {
			t.Errorf("another project reads it: %v", err)
		}
		if all, err := tx.Releases(ctx, "weather"); err != nil || len(all) != 1 {
			t.Errorf("list: %v %v", all, err)
		}
		events, err := tx.ReleaseEvents(ctx, "weather", one.ID)
		if err != nil || len(events) != 2 || events[0].Type != "admitted" || !events[0].CreatedAt.Equal(began) || !json.Valid(events[0].Detail) {
			t.Errorf("events: %+v %v", events, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDueReleasesAndLastGood(t *testing.T) {
	store := openAs(t, testkit.Managed(t).RuntimeURL)
	ctx := context.Background()
	due, later, done := record(testkit.UUID(), "a", "one", release.Running), record(testkit.UUID(), "b", "two", release.Running), record(testkit.UUID(), "c", "one", release.Failed)
	later.Due, done.Due = began.Add(time.Minute), time.Time{}
	err := store.Write(ctx, func(tx control.Tx) error {
		for _, s := range []release.State{due, later, done} {
			if created, err := tx.InsertRelease(ctx, s); err != nil || !created {
				t.Fatal(created, err)
			}
		}
		for _, tc := range []struct {
			deployment string
			now        time.Time
			want       []string
		}{{"one", began, []string{due.ID}}, {"one", began.Add(-time.Second), nil}, {"two", began, nil}, {"two", began.Add(time.Minute), []string{later.ID}}} {
			got, err := tx.DueReleases(ctx, "weather", tc.deployment, tc.now)
			if err != nil || len(got) != len(tc.want) || len(got) > 0 && got[0] != tc.want[0] {
				t.Errorf("due in %s at %v: %v %v", tc.deployment, tc.now, got, err)
			}
		}
		if image, err := tx.LastGood(ctx, "weather", "one", "dev"); err != nil || image != "" {
			t.Errorf("last good before any: %q %v", image, err)
		}
		for _, image := range []string{"sha256:1", "sha256:2"} {
			s := due
			s.Image = image
			if err := tx.SetLastGood(ctx, s, "dev", began); err != nil {
				t.Fatal(err)
			}
		}
		if image, err := tx.LastGood(ctx, "weather", "one", "dev"); err != nil || image != "sha256:2" {
			t.Errorf("last good: %q %v", image, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOneOpenReleaseForEachDeployment(t *testing.T) {
	store := openAs(t, testkit.Managed(t).RuntimeURL)
	ctx := context.Background()
	insert := func(request string, status release.Status) error {
		return store.Write(ctx, func(tx control.Tx) error {
			_, err := tx.InsertRelease(ctx, record(testkit.UUID(), request, "release", status))
			return err
		})
	}
	for request, status := range map[string]release.Status{"a": release.Completed, "b": release.Superseded, "c": release.Held} {
		if err := insert(request, status); err != nil {
			t.Fatal(err)
		}
	}
	for _, status := range []release.Status{release.Running, release.Waiting, release.Held} {
		if err := insert("d", status); err == nil {
			t.Errorf("a second open release, %s, was stored", status)
		}
	}
}

func TestReleaseSchemaRightsAndVersions(t *testing.T) {
	database := testkit.Managed(t)
	store := openAs(t, database.RuntimeURL)
	ctx := context.Background()
	s := record(testkit.UUID(), "a", "release", release.Running)
	if err := store.Write(ctx, func(tx control.Tx) error {
		if _, err := tx.InsertRelease(ctx, s); err != nil {
			return err
		}
		return tx.AppendReleaseEvents(ctx, s, began, release.Event{Type: "admitted", Detail: map[string]any{}})
	}); err != nil {
		t.Fatal(err)
	}
	database.Exec(testkit.ReleaseSchema(t)) // again, as at every start
	if rows := database.Query(`SELECT count(*) FROM beacon_release.releases`); rows[0][0] != "1" {
		t.Fatal("applying the schema again lost a release")
	}

	runtime, err := pgx.Connect(ctx, database.RuntimeURL)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(ctx)
	for _, statement := range []string{
		`UPDATE beacon_release.events SET type = 'x'`, `DELETE FROM beacon_release.events`, `TRUNCATE beacon_release.events`,
		`DELETE FROM beacon_release.releases`, `CREATE TABLE beacon_release.mine ()`, `UPDATE beacon_release.migration SET version = 9`,
		`DELETE FROM beacon_release.last_good`,
	} {
		if _, err := runtime.Exec(ctx, statement); err == nil || !strings.Contains(err.Error(), "42501") {
			t.Errorf("the runtime role may run %q: %v", statement, err)
		}
	}

	// A newer image may have been here. This one leaves its schema alone, so
	// that the database still starts, and the controller refuses to use it.
	database.Exec(`UPDATE beacon_release.migration SET version = 2`)
	database.Exec(testkit.ReleaseSchema(t))
	if rows := database.Query(`SELECT version FROM beacon_release.migration`); rows[0][0] != "2" {
		t.Fatal("an older image changed a newer schema")
	}
	if err := store.VerifyReleases(ctx); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Errorf("version 2 was accepted: %v", err)
	}
	database.Exec(`UPDATE beacon_release.migration SET version = 1; GRANT DELETE ON beacon_release.events TO beacon_runtime`)
	if err := store.VerifyReleases(ctx); err == nil {
		t.Error("a role that can rewrite history was accepted")
	}
	database.Exec(`DROP SCHEMA beacon_release CASCADE`)
	if err := store.VerifyReleases(ctx); err == nil || !strings.Contains(err.Error(), "beacon_release") {
		t.Errorf("a missing schema: %v", err)
	}
	if _, err := store.VerifyManaged(ctx); err != nil {
		t.Errorf("an installation without releases no longer starts: %v", err)
	}
}
