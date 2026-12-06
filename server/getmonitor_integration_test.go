//go:build integration
// +build integration

package server

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	"go.ntppool.org/monitor/ntpdb"
	sctx "go.ntppool.org/monitor/server/context"
	"go.ntppool.org/monitor/testutil"
)

func TestGetMonitorDeleted(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// The packages' integration tests share one database and run in
	// parallel. testutil.CleanupTestData deletes every row with an id in
	// 1000-9999, so use ids outside that range (and outside the 90000-96999
	// ids other packages' tests use) and delete only our own rows.
	const (
		accountID = 97000
		v4ID      = 97001
		v6ID      = 97002
		oldV6ID   = 97003
		tlsName   = "deleted-test.devel.mon.ntppool.dev"
		v4        = "192.0.2.40"
		v6        = "2001:db8::40"
	)

	cleanup := func() {
		stmts := []struct {
			sql string
			id  int64
		}{
			{"DELETE FROM monitors WHERE account_id = $1", accountID},
			{"DELETE FROM accounts WHERE id = $1", accountID},
		}
		for _, s := range stmts {
			if _, err := tdb.Exec(tdb.Context(), s.sql, s.id); err != nil {
				t.Logf("cleanup %q: %v", s.sql, err)
			}
		}
	}
	cleanup()
	defer cleanup()

	srv := &Server{
		ctx: tdb.Context(),
		db:  ntpdb.NewWrappedQuerier(ntpdb.New(tdb.Pool)),
	}

	// deleteRow marks a monitor row deleted at the given time.
	deleteRow := func(t *testing.T, id int64, at time.Time) {
		t.Helper()
		_, err := tdb.Exec(tdb.Context(),
			"UPDATE monitors SET status='deleted', deleted_on=$2, is_current=NULL WHERE id=$1", id, at)
		testutil.AssertNoError(t, err, "delete monitor row")
	}

	t1 := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	t2 := t1.Add(24 * time.Hour)

	tests := []struct {
		name  string
		setup func(t *testing.T)
		ip    string
		// wantMsg is empty when getMonitor should succeed
		wantMsg    string
		wantDetail *apiv2.MonitorDeleted
	}{
		{
			name: "current",
			setup: func(t *testing.T) {
				factory.CreateTestMonitor(t, v4ID, tlsName, accountID, v4, "active")
			},
			ip: v4,
		},
		{
			name: "one address deleted",
			setup: func(t *testing.T) {
				factory.CreateTestMonitor(t, v4ID, tlsName, accountID, v4, "active")
				factory.CreateTestMonitor(t, v6ID, tlsName, accountID, v6, "active")
				deleteRow(t, v6ID, t1)
			},
			ip:      v6,
			wantMsg: "monitor address deleted",
			wantDetail: &apiv2.MonitorDeleted{
				DeletedOn:      timestamppb.New(t1),
				TlsName:        tlsName,
				IpBytes:        netip.MustParseAddr(v6).AsSlice(),
				MonitorRemains: true,
			},
		},
		{
			name: "whole monitor deleted",
			setup: func(t *testing.T) {
				factory.CreateTestMonitor(t, v4ID, tlsName, accountID, v4, "active")
				factory.CreateTestMonitor(t, v6ID, tlsName, accountID, v6, "active")
				deleteRow(t, v4ID, t1)
				deleteRow(t, v6ID, t1)
			},
			ip:      v4,
			wantMsg: "monitor address deleted",
			wantDetail: &apiv2.MonitorDeleted{
				DeletedOn:      timestamppb.New(t1),
				TlsName:        tlsName,
				IpBytes:        netip.MustParseAddr(v4).AsSlice(),
				MonitorRemains: false,
			},
		},
		{
			name: "deleted twice",
			setup: func(t *testing.T) {
				factory.CreateTestMonitor(t, v4ID, tlsName, accountID, v4, "active")
				factory.CreateTestMonitor(t, oldV6ID, tlsName, accountID, v6, "active")
				// (tls_name, ip_version) is unique, so the older
				// row gives up its ip_version. (ip, is_current) is
				// unique too; deleting the row first frees the
				// address for the newer one.
				_, err := tdb.Exec(tdb.Context(), "UPDATE monitors SET ip_version=NULL WHERE id=$1", oldV6ID)
				testutil.AssertNoError(t, err, "clear ip_version")
				deleteRow(t, oldV6ID, t1)
				factory.CreateTestMonitor(t, v6ID, tlsName, accountID, v6, "active")
				deleteRow(t, v6ID, t2)
			},
			ip:      v6,
			wantMsg: "monitor address deleted",
			wantDetail: &apiv2.MonitorDeleted{
				DeletedOn:      timestamppb.New(t2),
				TlsName:        tlsName,
				IpBytes:        netip.MustParseAddr(v6).AsSlice(),
				MonitorRemains: true,
			},
		},
		{
			name: "no row",
			setup: func(t *testing.T) {
				factory.CreateTestMonitor(t, v4ID, tlsName, accountID, v4, "active")
			},
			ip:      "192.0.2.99",
			wantMsg: "no such monitor",
		},
		{
			name: "v3 lookup",
			setup: func(t *testing.T) {
				factory.CreateTestMonitor(t, v4ID, tlsName, accountID, v4, "active")
				deleteRow(t, v4ID, t1)
			},
			ip:      "",
			wantMsg: "no such monitor",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup()
			factory.CreateTestAccount(t, accountID, "test@example.com")
			tt.setup(t)

			ctx := context.WithValue(tdb.Context(), sctx.CertificateKey, tlsName)
			mon, _, err := srv.getMonitor(ctx, tt.ip)

			if tt.wantMsg == "" {
				testutil.AssertNoError(t, err, "getMonitor")
				if mon == nil {
					t.Fatal("no monitor returned")
				}
				return
			}

			cerr, ok := errors.AsType[*connect.Error](err)
			if !ok {
				t.Fatalf("got %v, want a connect error", err)
			}
			testutil.AssertEqual(t, connect.CodeNotFound, cerr.Code(), "code")
			testutil.AssertEqual(t, tt.wantMsg, cerr.Message(), "message")

			if tt.wantDetail == nil {
				testutil.AssertEqual(t, 0, len(cerr.Details()), "detail count")
				return
			}
			testutil.AssertEqual(t, 1, len(cerr.Details()), "detail count")
			msg, err := connectproto.UnmarshalErrorDetail(cerr.Details()[0])
			testutil.AssertNoError(t, err, "unmarshal detail")
			got, ok := msg.(*apiv2.MonitorDeleted)
			if !ok {
				t.Fatalf("detail is %T, want *MonitorDeleted", msg)
			}
			testutil.AssertEqual(t, tt.wantDetail.TlsName, got.TlsName, "tls_name")
			testutil.AssertEqual(t, string(tt.wantDetail.IpBytes), string(got.IpBytes), "ip_bytes")
			testutil.AssertEqual(t, tt.wantDetail.DeletedOn.AsTime().Unix(), got.DeletedOn.AsTime().Unix(), "deleted_on")
			testutil.AssertEqual(t, tt.wantDetail.MonitorRemains, got.MonitorRemains, "monitor_remains")
		})
	}
}
