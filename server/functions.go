package server

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"
	otrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.ntppool.org/common/database"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/ulid"
	"go.ntppool.org/monitor/client/config/checkconfig"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	"go.ntppool.org/monitor/ntpdb"
	sctx "go.ntppool.org/monitor/server/context"
	"go.ntppool.org/monitor/server/jwt"
)

func (srv *Server) getMonitor(ctx context.Context, monIP string) (*ntpdb.Monitor, *ntpdb.Account, error) {
	log := logger.FromContext(ctx)

	cn := getCertificateName(ctx)

	log.DebugContext(ctx, "getMonitor", "cn", cn, "monIP", monIP)

	row, err := srv.db.GetMonitorTLSNameIP(ctx, ntpdb.GetMonitorTLSNameIPParams{
		TlsName: pgtype.Text{String: cn, Valid: true},
		Ip:      pgtype.Text{String: monIP, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, srv.noCurrentMonitor(ctx, cn, monIP)
		}
		return nil, nil, err
	}

	return &row.Monitor, &row.Account, nil
}

// noCurrentMonitor builds the not_found error for a lookup that found no
// current row. When the address was deleted, the error carries a
// MonitorDeleted detail so the agent can tell that from a plain miss.
// The empty address of a v3 lookup never gets one.
func (srv *Server) noCurrentMonitor(ctx context.Context, cn, monIP string) error {
	noMonitor := connect.NewError(connect.CodeNotFound, "no such monitor")
	if monIP == "" {
		return noMonitor
	}

	del, err := srv.db.GetDeletedMonitorTLSNameIP(ctx, ntpdb.GetDeletedMonitorTLSNameIPParams{
		TlsName: pgtype.Text{String: cn, Valid: true},
		Ip:      pgtype.Text{String: monIP, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return noMonitor
	}
	if err != nil {
		return fmt.Errorf("deleted monitor lookup: %w", err)
	}

	ipBytes, err := netip.ParseAddr(monIP)
	if err != nil {
		return fmt.Errorf("deleted monitor address %q: %w", monIP, err)
	}

	msg := &apiv2.MonitorDeleted{
		TlsName:        cn,
		IpBytes:        ipBytes.AsSlice(),
		MonitorRemains: del.MonitorRemains,
	}
	if del.DeletedOn.Valid {
		msg.DeletedOn = timestamppb.New(del.DeletedOn.Time)
	}
	detail, err := connectproto.NewErrorDetail(msg)
	if err != nil {
		return fmt.Errorf("deleted monitor detail: %w", err)
	}

	logger.FromContext(ctx).InfoContext(ctx, "monitor address deleted",
		"tls_name", cn,
		"ip", monIP,
		"deleted_on", del.DeletedOn.Time,
		"monitor_remains", del.MonitorRemains,
	)

	return connect.NewError(connect.CodeNotFound, "monitor address deleted").WithDetail(detail)
}

func (srv *Server) getMonitorConfig(ctx context.Context, monitor *ntpdb.Monitor) (*ntpdb.MonitorConfig, error) {
	span := otrace.SpanFromContext(ctx)

	// log := srv.log

	var cfg *ntpdb.MonitorConfig

	smon, err := ntpdb.GetSystemMonitor(ctx, srv.db, "settings", monitor.IpVersion)
	if err == nil {
		cfg, err = monitor.GetConfigWithDefaults(smon.Config)
		if err != nil {
			return nil, err
		}
		span.AddEvent("Merged Configs")
	} else {
		cfg, err = monitor.GetConfig()
		if err != nil {
			return nil, err
		}
		span.AddEvent("Single Config")
	}

	return cfg, nil
}

func (srv *Server) GetConfig(ctx context.Context, monIP string) (*ntpdb.MonitorConfig, error) {
	log := logger.FromContext(ctx)
	span := otrace.SpanFromContext(ctx)

	ua := ctx.Value(sctx.ClientVersionKey).(string)
	log.DebugContext(ctx, "GetConfig", "user-agent", ua)

	monitor, _, err := srv.getMonitor(ctx, monIP)
	if err != nil {
		return nil, err
	}
	if err := srv.db.UpdateMonitorSeen(ctx, ntpdb.UpdateMonitorSeenParams{
		ID:       monitor.ID,
		LastSeen: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}); err != nil {
		// Log warning but don't fail the request
		log.WarnContext(ctx, "failed to update monitor seen", "err", err)
	}
	span.AddEvent("UpdateMonitorSeen")

	if !monitor.IsLive() {
		return nil, connect.NewError(connect.CodePermissionDenied, "monitor not active")
	}

	// the client always starts by getting a config, so we track the user-agent here
	if err = srv.updateUserAgent(ctx, monitor); err != nil {
		log.Error("error updating user-agent", "err", err)
	}

	cfg, err := srv.getMonitorConfig(ctx, monitor)
	if err != nil {
		return nil, fmt.Errorf("get monitor config: %w", err)
	}

	if key := srv.cfg.JWTKey; len(key) > 0 {
		jwtToken, err := jwt.GetToken(key, monitor.TlsName.String, jwt.KeyTypeStandard)
		if err != nil {
			log.Error("error generating jwtToken", "err", err)
		}

		mqttPrefix := fmt.Sprintf("/%s/monitors", srv.cfg.DeploymentEnv)

		if len(jwtToken) > 0 {
			cfg.MQTT = &checkconfig.MQTTConfig{
				Host:   "mqtt.ntppool.net",
				Port:   1883,
				JWT:    []byte(jwtToken),
				Prefix: mqttPrefix,
			}
		}
	} else {
		log.Error("JWTKey not configured")
	}

	return cfg, nil
}

func (srv *Server) signatureIPData(monitorID int64, batchID []byte, ip *netip.Addr) ([][]byte, error) {
	monIDb := strconv.AppendInt([]byte{}, monitorID, 10)

	ipb, err := ip.MarshalBinary()
	if err != nil {
		return nil, err
	}

	data := [][]byte{monIDb, batchID, ipb}

	return data, nil
}

func (srv *Server) SignIPs(monitorID int64, batchID []byte, ip *netip.Addr) ([]byte, error) {
	data, err := srv.signatureIPData(monitorID, batchID, ip)
	if err != nil {
		return nil, err
	}
	return srv.tokens.SignBytes(data...)
}

func (srv *Server) ValidateIPs(signature []byte, monitorID int64, batchID []byte, ip *netip.Addr) (bool, error) {
	data, err := srv.signatureIPData(monitorID, batchID, ip)
	if err != nil {
		return false, err
	}
	return srv.tokens.ValidateBytes(signature, data...)
}

type ServerListResponse struct {
	BatchID []byte
	Config  *ntpdb.MonitorConfig
	Servers []ntpdb.Server
	// BatchLimit is the limit of the query that selected Servers.
	BatchLimit int32
	monitor    *ntpdb.Monitor
}

func (srv *Server) GetServers(ctx context.Context, monID string) (*ServerListResponse, error) {
	log := logger.FromContext(ctx)
	span := otrace.SpanFromContext(ctx)

	monitor, acc, err := srv.getMonitor(ctx, monID)
	if err != nil {
		return nil, err
	}

	if err := srv.db.UpdateMonitorSeen(ctx, ntpdb.UpdateMonitorSeenParams{
		ID:       monitor.ID,
		LastSeen: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}); err != nil {
		// Log warning but don't fail the request
		log.WarnContext(ctx, "failed to update monitor seen", "err", err)
	}

	if !monitor.IsLive() {
		return nil, connect.NewError(connect.CodePermissionDenied, "monitor not active")
	}

	settings := srv.settings.Current()

	interval := settings.IntervalActive
	if monitor.Status != ntpdb.MonitorsStatusActive {
		interval = settings.IntervalTesting
	}

	p := ntpdb.GetServersParams{
		MonitorID:                monitor.ID,
		IpVersion:                ntpdb.ServersIpVersion(monitor.IpVersion.MonitorsIpVersion.String()),
		IntervalSeconds:          interval.Seconds(),
		IntervalSecondsTesting:   settings.IntervalTesting.Seconds(),
		NewCandidateSeconds:      settings.NewCandidateWindow.Seconds(),
		IntervalSecondsCandidate: settings.IntervalCandidate.Seconds(),
		IntervalSecondsAll:       settings.IntervalAll.Seconds(),
		Limit:                    settings.BatchSize,
		Offset:                   0,
	}

	now := time.Now()
	batchID, err := ulid.MakeULID(now)
	if err != nil {
		return nil, err
	}

	span.SetAttributes(attribute.String("batchID", batchID.String()))

	mcfg, err := srv.getMonitorConfig(ctx, monitor)
	if err != nil {
		return nil, err
	}

	var list *ServerListResponse
	var rows []ntpdb.GetServersRow
	err = database.WithTransaction(ctx, srv.db, func(ctx context.Context, db ntpdb.QuerierTx) error {
		var err error
		rows, err = db.GetServers(ctx, p)
		if err != nil {
			return err
		}

		servers := make([]ntpdb.Server, len(rows))
		for i, row := range rows {
			servers[i] = row.Server
		}

		span.AddEvent("GetServers DB select", otrace.WithAttributes(attribute.Int("serverCount", len(servers))))

		bidb, err := batchID.MarshalText()
		if err != nil {
			return err
		}

		list = &ServerListResponse{
			BatchID:    bidb,
			Config:     mcfg,
			Servers:    servers,
			BatchLimit: p.Limit,
			monitor:    monitor,
		}

		if count := len(servers); count > 0 {
			accountIDToken := ""
			accountID := "0"
			if acc != nil {
				accountIDToken = acc.IDToken.String
				accountID = strconv.Itoa(int(acc.ID))
			}
			srv.m.TestsRequested.WithLabelValues(
				monitor.TlsName.String,
				monitor.IpVersion.MonitorsIpVersion.String(),
				accountIDToken,
				accountID,
			).Add(float64(count))

			now := pgtype.Timestamptz{Time: time.Now(), Valid: true}

			ids := make([]int64, len(servers))
			for i, s := range servers {
				ids[i] = s.ID
			}

			err = db.UpdateServerScoreQueue(
				ctx,
				ntpdb.UpdateServerScoreQueueParams{
					MonitorID: monitor.ID,
					QueueTs:   now,
					ServerIds: ids,
				},
			)
			if err != nil {
				return err
			}

		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	ipVersion := monitor.IpVersion.MonitorsIpVersion.String()
	recordHandouts(srv.m, ipVersion, rows, time.Now())
	span.SetAttributes(handoutSpanAttributes(rows)...)

	return list, nil
}

func parseClientVersion(ua string) string {
	ua = strings.TrimPrefix(ua, "ntppool-monitor/")
	ua = strings.TrimPrefix(ua, "ntpmon/")
	ua = strings.TrimPrefix(ua, "ntppool-agent/")
	return ua
}

func (srv *Server) updateUserAgent(ctx context.Context, mon *ntpdb.Monitor) error {
	ua := ctx.Value(sctx.ClientVersionKey).(string)

	ua = parseClientVersion(ua)

	if ua != mon.ClientVersion {
		if err := srv.db.UpdateMonitorVersion(ctx, ntpdb.UpdateMonitorVersionParams{
			ClientVersion: ua,
			ID:            mon.ID,
		}); err != nil {
			// Log warning but don't fail the request
			log := logger.FromContext(ctx)
			log.WarnContext(ctx, "failed to update monitor version", "err", err)
		}
	}

	return nil
}
