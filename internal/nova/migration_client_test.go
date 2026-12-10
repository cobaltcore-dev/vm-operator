// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// capturedRequest is a request seen by actionServer.
type capturedRequest struct {
	method       string
	path         string
	microversion string
	body         map[string]any
}

// actionServer records every request and answers with status.
func actionServer(t *testing.T, status int, got *[]capturedRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading body: %v", err)
		}
		var body map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decoding body %q: %v", raw, err)
			}
		}
		*got = append(*got, capturedRequest{
			method:       r.Method,
			path:         r.URL.Path,
			microversion: r.Header.Get("X-OpenStack-Nova-API-Version"),
			body:         body,
		})
		w.WriteHeader(status)
	}))
}

func TestLiveMigrateServer(t *testing.T) {
	var got []capturedRequest
	srv := actionServer(t, http.StatusAccepted, &got)
	defer srv.Close()
	c := newTestOpenStackClient(srv, "tok", "2.1")

	if err := c.LiveMigrateServer(context.Background(), "vm-1", nil, nil); err != nil {
		t.Fatal(err)
	}
	host, block := "node002", false
	if err := c.LiveMigrateServer(context.Background(), "vm-1", &host, &block); err != nil {
		t.Fatal(err)
	}

	if len(got) != 2 || got[0].method != http.MethodPost || got[0].path != "/servers/vm-1/action" {
		t.Fatalf("requests = %+v", got)
	}
	if got[0].microversion != microversionLiveMigrate {
		t.Errorf("microversion = %q, want %q", got[0].microversion, microversionLiveMigrate)
	}
	auto := got[0].body["os-migrateLive"].(map[string]any)
	if h, ok := auto["host"]; !ok || h != nil || auto["block_migration"] != "auto" {
		t.Errorf("scheduler-picked body = %v", auto)
	}
	pinned := got[1].body["os-migrateLive"].(map[string]any)
	if pinned["host"] != "node002" || pinned["block_migration"] != false {
		t.Errorf("pinned body = %v", pinned)
	}
	if c.compute.Microversion != "2.1" {
		t.Errorf("shared client microversion changed to %q", c.compute.Microversion)
	}
}

func TestMigrateServer(t *testing.T) {
	var got []capturedRequest
	srv := actionServer(t, http.StatusAccepted, &got)
	defer srv.Close()
	c := newTestOpenStackClient(srv, "tok", "")

	host := "node002"
	if err := c.MigrateServer(context.Background(), "vm-1", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.MigrateServer(context.Background(), "vm-1", &host); err != nil {
		t.Fatal(err)
	}
	if v, ok := got[0].body["migrate"]; !ok || v != nil {
		t.Errorf("scheduler-picked body = %v, want {\"migrate\": null}", got[0].body)
	}
	if got[1].body["migrate"].(map[string]any)["host"] != "node002" {
		t.Errorf("pinned body = %v", got[1].body)
	}
	if got[0].microversion != microversionMigrate {
		t.Errorf("microversion = %q, want %q", got[0].microversion, microversionMigrate)
	}
}

func TestEvacuateServer(t *testing.T) {
	var got []capturedRequest
	srv := actionServer(t, http.StatusOK, &got)
	defer srv.Close()
	c := newTestOpenStackClient(srv, "tok", "")

	host := "node003"
	if err := c.EvacuateServer(context.Background(), "vm-1", &host); err != nil {
		t.Fatal(err)
	}
	if got[0].body["evacuate"].(map[string]any)["host"] != "node003" || got[0].microversion != microversionEvacuate {
		t.Errorf("request = %+v", got[0])
	}
}

func TestConfirmResize(t *testing.T) {
	var got []capturedRequest
	srv := actionServer(t, http.StatusNoContent, &got)
	defer srv.Close()
	c := newTestOpenStackClient(srv, "tok", "")

	if err := c.ConfirmResize(context.Background(), "vm-1"); err != nil {
		t.Fatal(err)
	}
	if v, ok := got[0].body["confirmResize"]; !ok || v != nil {
		t.Errorf("body = %v", got[0].body)
	}
}

func TestMigrationAction_rejected(t *testing.T) {
	var got []capturedRequest
	srv := actionServer(t, http.StatusConflict, &got)
	defer srv.Close()
	c := newTestOpenStackClient(srv, "tok", "")

	err := c.MigrateServer(context.Background(), "vm-1", nil)
	if err == nil || !IsNovaClientError(err) {
		t.Fatalf("err = %v, want a nova client error", err)
	}
}

func TestIsNovaClientError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusBadRequest}, true},
		{gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusConflict}, true},
		{gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusUnauthorized}, false},
		{gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusServiceUnavailable}, false},
		{errors.New("connection reset"), false},
	}
	for _, tt := range tests {
		if got := IsNovaClientError(tt.err); got != tt.want {
			t.Errorf("IsNovaClientError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestListMigrations_followsPagination(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-OpenStack-Nova-API-Version"); got != microversionMigrations {
			t.Errorf("microversion = %q, want %q", got, microversionMigrations)
		}
		if got := r.URL.Query().Get("instance_uuid"); got != "vm-1" {
			t.Errorf("instance_uuid = %q", got)
		}
		if r.URL.Query().Get("marker") == "" {
			writeJSON(t, w, `{"migrations":[{"id":2,"uuid":"m-2","status":"running","migration_type":"live-migration","created_at":"2026-12-08T11:00:00.000000"}],
				"migrations_links":[{"rel":"next","href":"`+srvURL+`/os-migrations?instance_uuid=vm-1&marker=m-2"}]}`)
			return
		}
		writeJSON(t, w, `{"migrations":[{"id":1,"uuid":"m-1","status":"completed","migration_type":"live-migration","created_at":"2026-12-08T10:00:00.000000"}]}`)
	}))
	defer srv.Close()
	srvURL = srv.URL
	c := newTestOpenStackClient(srv, "tok", "")

	vm := "vm-1"
	got, err := c.ListMigrations(context.Background(), migrations.ListOpts{InstanceID: &vm})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].UUID != "m-2" || got[1].UUID != "m-1" || got[1].CreatedAt.IsZero() {
		t.Fatalf("migrations = %+v", got)
	}
}

func TestListMigrations_stopsOnRepeatedPage(t *testing.T) {
	var srvURL string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSON(t, w, `{"migrations":[{"id":1,"uuid":"m-1"}],"migrations_links":[{"rel":"next","href":"`+srvURL+`/os-migrations?marker=m-1"}]}`)
	}))
	defer srv.Close()
	srvURL = srv.URL
	c := newTestOpenStackClient(srv, "tok", "")

	got, err := c.ListMigrations(context.Background(), migrations.ListOpts{})
	if err != nil || len(got) != 1 || calls != 2 {
		t.Fatalf("got %d migrations in %d calls (err %v)", len(got), calls, err)
	}
}

func TestMeteredOpenStackClient_MigrationOutcomes(t *testing.T) {
	m := NewMetrics()
	reg := prometheus.NewRegistry()
	if err := reg.Register(m); err != nil {
		t.Fatalf("registering metrics: %v", err)
	}
	delegate := &fakeOpenStackClient{}
	c := NewMeteredOpenStackClient(delegate, m)
	ctx := context.Background()

	if err := c.LiveMigrateServer(ctx, "vm", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.ConfirmResize(ctx, "vm"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListMigrations(ctx, migrations.ListOpts{}); err != nil {
		t.Fatal(err)
	}
	delegate.actionErr = errors.New("boom")
	if err := c.MigrateServer(ctx, "vm", nil); err == nil {
		t.Fatal("expected error")
	}
	if err := c.EvacuateServer(ctx, "vm", nil); err == nil {
		t.Fatal("expected error")
	}

	want := `
# HELP vm_operator_nova_api_requests_total Total number of Nova API requests by method and outcome.
# TYPE vm_operator_nova_api_requests_total counter
vm_operator_nova_api_requests_total{method="confirm_resize",outcome="success"} 1
vm_operator_nova_api_requests_total{method="evacuate_server",outcome="error"} 1
vm_operator_nova_api_requests_total{method="list_migrations",outcome="success"} 1
vm_operator_nova_api_requests_total{method="live_migrate_server",outcome="success"} 1
vm_operator_nova_api_requests_total{method="migrate_server",outcome="error"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "vm_operator_nova_api_requests_total"); err != nil {
		t.Error(err)
	}
}
