package server

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/attribute"
	otrace "go.opentelemetry.io/otel/trace"

	"go.ntppool.org/common/database"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/tracing"
	"go.ntppool.org/common/version"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	"go.ntppool.org/monitor/ntpdb"
	"go.ntppool.org/monitor/scorer/statusscore"
)

type CounterOpt struct {
	Name    string
	Counter int
}

type SubmitCounters struct {
	Ok         *CounterOpt
	Offset     *CounterOpt
	Timeout    *CounterOpt
	Sig        *CounterOpt
	BatchOrder *CounterOpt
}

func newSubmitCounters() *SubmitCounters {
	return &SubmitCounters{
		Ok:         &CounterOpt{"ok", 0},
		Offset:     &CounterOpt{"offset", 0},
		Timeout:    &CounterOpt{"timeout", 0},
		Sig:        &CounterOpt{"signature_validation", 0},
		BatchOrder: &CounterOpt{"batch_out_of_order", 0},
	}
}

type SubmitResultsParam struct {
	Version int32
	List    []*apiv2.ServerStatus
	BatchId []byte
}

func (srv *Server) SubmitResults(ctx context.Context, in SubmitResultsParam, monIP string) (bool, error) {
	span := otrace.SpanFromContext(ctx)
	now := time.Now()
	log := logger.FromContext(ctx)

	monitor, account, err := srv.getMonitor(ctx, monIP)
	if err != nil {
		// a missing or deleted monitor is the caller's problem, and
		// getMonitor logs the deleted case
		if connect.CodeOf(err) != connect.CodeNotFound {
			log.ErrorContext(ctx, "get monitor error", "err", err)
		}
		return false, err
	}

	log = log.With("mon_id", monitor.ID)

	if !monitor.IsLive() {
		return false, connect.NewError(connect.CodePermissionDenied, "monitor not active")
	}

	// features := struct {
	// 	Packets bool
	// }{}

	if in.Version < 2 || in.Version > 4 {
		return false, connect.NewError(connect.CodeInvalidArgument, "unsupported data version")
	}

	// if in.Version >= 5 {
	// 	features.Packets = true
	// }

	counters := newSubmitCounters()

	defer func() {
		for _, c := range []*CounterOpt{
			counters.Ok, counters.Offset,
			counters.Timeout, counters.Sig,
			counters.BatchOrder,
		} {
			accountIDToken := ""
			accountID := "0"
			if account != nil {
				accountIDToken = account.IDToken.String
				accountID = strconv.Itoa(int(account.ID))
			}
			srv.m.TestsCompleted.WithLabelValues(
				monitor.TlsName.String,
				monitor.IpVersion.MonitorsIpVersion.String(),
				c.Name,
				strconv.Itoa(int(in.Version)),
				accountIDToken,
				accountID,
			).Add(float64(c.Counter))
		}
	}()

	batchID := ulid.ULID{}
	if err := batchID.UnmarshalText(in.BatchId); err != nil {
		return false, connect.NewError(connect.CodeInvalidArgument, "invalid batch ID").WithCause(err)
	}

	span.SetAttributes(attribute.String("batchID", batchID.String()))
	log = log.With("batchID", batchID.String())

	// so the scorer's logs carry the monitor and batch too
	ctx = logger.NewContext(ctx, log)

	batchTime := ulid.Time(batchID.Time())

	lastSubmit := monitor.LastSubmit
	if lastSubmit.Valid {
		log.DebugContext(ctx, "previous batch timestamp", "last_submit", lastSubmit.Time.String())
	} else {
		log.InfoContext(ctx, "monitor had no last submit!")
	}

	if batchTime.Before(lastSubmit.Time) {
		log.Warn("new batch is older than previous batch",
			"last_submit", lastSubmit.Time.String(),
			"new_submit", batchTime.String(),
		)
		// todo: add safety check of setting the monitor status to 'testing' ?

		counters.BatchOrder.Counter += len(in.List)

		span.AddEvent("Out of order batch", otrace.WithAttributes(attribute.String("previous", lastSubmit.Time.String())))

		return false, connect.NewError(connect.CodeInvalidArgument, "invalid batch submission: older than the previous batch")
	}

	if err := srv.db.UpdateMonitorSubmit(ctx, ntpdb.UpdateMonitorSubmitParams{
		ID:         monitor.ID,
		LastSubmit: pgtype.Timestamptz{Time: batchTime, Valid: true},
		LastSeen:   pgtype.Timestamptz{Time: now, Valid: true},
	}); err != nil {
		// Log warning but don't fail the request
		log.WarnContext(ctx, "failed to update monitor submit", "err", err)
	}

	clientVersion := monitor.ClientVersion
	if idx := strings.Index(clientVersion, "/"); idx >= 0 {
		clientVersion = clientVersion[0:idx]
	}

	safeZeroOffset := version.CheckVersion(clientVersion, "v3.8.5")
	// log.InfoContext(ctx, "safeZeroOffset", "version", monitor.ClientVersion, "isSafe", safeZeroOffset)

	bidb, _ := batchID.MarshalText()

	// closure to have a function for the tracing span
	rv, err := func() (bool, error) {
		ctx, span := tracing.Start(ctx, "processStatus")
		defer span.End()

		for i, status := range in.List {

			if in.Version > 2 {
				ticketOk, err := srv.ValidateIPs(status.Ticket, monitor.ID, bidb, status.GetIP())
				if err != nil || !ticketOk {
					span.AddEvent("signature validation failed")
					log.Error("signature validation failed", "test_ip", status.GetIP().String(), "err", err)
					counters.Sig.Counter += len(in.List) - i
					return false, connect.NewError(connect.CodeInvalidArgument, "signature validation failed")
				}
			}

			if !safeZeroOffset {
				// client might have broken error handling for some
				// network errors, so don't trust zero offset.
				if status.Stratum == 0 && status.Offset.AsDuration() == 0 {
					if status.Error == "" {
						status.Offset = nil
						status.Error = "untrusted zero offset"
					}
				}
			}

			err = srv.processStatus(ctx, monitor, status, counters)
			if err != nil {
				span.AddEvent("error processing status", otrace.WithAttributes(attribute.String("error", err.Error())))
				log.Error("error processing status", "status", status, "err", err)
				return false, fmt.Errorf("process status: %w", err)
			}
		}

		return true, nil
	}()

	return rv, err
}

func (srv *Server) processStatus(ctx context.Context, monitor *ntpdb.Monitor, status *apiv2.ServerStatus, counters *SubmitCounters) error {
	return database.WithTransaction(ctx, srv.db, func(ctx context.Context, db ntpdb.QuerierTx) error {
		server, err := db.GetServerIP(ctx, status.GetIP().String())
		if err != nil {
			return err
		}
		serverScore, err := db.GetServerScore(ctx, ntpdb.GetServerScoreParams{
			MonitorID: monitor.ID,
			ServerID:  server.ID,
		})
		if err != nil {
			return err
		}

		scorer := statusscore.NewScorer(statusscore.Options{
			AllowLeapAnnouncements: srv.settings.Current().AllowLeapAnnouncements,
		})

		score, err := scorer.Score(ctx, &server, status)
		if err != nil {
			return err
		}

		serverScore.ScoreRaw = (serverScore.ScoreRaw * 0.95) + score.Step
		if score.HasMaxScore {
			serverScore.ScoreRaw = math.Min(serverScore.ScoreRaw, score.MaxScore)
		}

		if status.Stratum > 0 {
			newStratum := pgtype.Int2{Int16: int16(status.Stratum), Valid: true}
			if !serverScore.Stratum.Valid || serverScore.Stratum.Int16 != newStratum.Int16 {
				if err := db.UpdateServerScoreStratum(ctx, ntpdb.UpdateServerScoreStratumParams{
					ID:      serverScore.ID,
					Stratum: newStratum,
				}); err != nil {
					return fmt.Errorf("updating server score stratum: %w", err)
				}
			}
			if !server.Stratum.Valid || int32(server.Stratum.Int16) != status.Stratum {
				if err := db.UpdateServerStratum(ctx, ntpdb.UpdateServerStratumParams{
					ID:      server.ID,
					Stratum: newStratum,
				}); err != nil {
					return fmt.Errorf("updating server stratum: %w", err)
				}
			}
		}

		if err := db.UpdateServerScore(ctx, ntpdb.UpdateServerScoreParams{
			ID:       serverScore.ID,
			ScoreTs:  pgtype.Timestamptz{Time: score.Ts.Time, Valid: true},
			ScoreRaw: serverScore.ScoreRaw,
		}); err != nil {
			return fmt.Errorf("updating server score: %w", err)
		}

		ls := ntpdb.InsertLogScoreParams{
			ServerID:   server.ID,
			MonitorID:  pgtype.Int8{Int64: monitor.ID, Valid: true},
			Ts:         score.Ts,
			Step:       score.Step,
			Offset:     score.Offset,
			Rtt:        score.Rtt,
			Score:      serverScore.ScoreRaw,
			Attributes: score.Attributes,
			Status:     ntpdb.NullServerScoresStatus{ServerScoresStatus: serverScore.Status, Valid: true},
		}

		_, err = db.InsertLogScore(ctx, ls)
		if err != nil {
			return err
		}

		// todo: have score give a category
		switch {
		case ls.Step == -5:
			counters.Timeout.Counter += 1
		case ls.Step < 1:
			counters.Offset.Counter += 1
		default:
			counters.Ok.Counter += 1
		}

		// todo:
		//   if NoResponse == true OR score is low and step == 1:
		//      mark for traceroute if it's not been done recently
		//      maybe track why we traceroute'd last?
		//      schedule new monitors?
		//   if step < 0 and retesting isn't recent, mark server_scores for retesting?

		// new schemas:
		//    traceroute_queue
		//       server_id, monitor_id, last_traceroute
		//

		return nil
	})
}
