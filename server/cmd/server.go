package cmd

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/abh/certman"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"go.ntppool.org/common/config/depenv"
	"go.ntppool.org/common/database/pgdb"
	"go.ntppool.org/common/health"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/metricsserver"
	"go.ntppool.org/common/version"

	apitls "go.ntppool.org/monitor/api/tls"
	"go.ntppool.org/monitor/client/config/checkconfig"
	"go.ntppool.org/monitor/mqttcm"
	"go.ntppool.org/monitor/ntpdb"
	"go.ntppool.org/monitor/server"
	sctx "go.ntppool.org/monitor/server/context"
	"go.ntppool.org/monitor/server/jwt"
	"go.ntppool.org/monitor/server/mqserver"
	"golang.org/x/sync/errgroup"
)

// serverAuthProvider wraps certman.CertMan to implement AuthProvider interface
// The server doesn't use API keys, so GetAPIKey returns empty string
type serverAuthProvider struct {
	*certman.CertMan
}

func (s *serverAuthProvider) GetAPIKey() string {
	return ""
}

func (s *serverAuthProvider) GetJWTToken(ctx context.Context) (string, error) {
	return "", errors.New("JWT tokens not supported on server side")
}

func wrapCertMan(cm *certman.CertMan) apitls.AuthProvider {
	return &serverAuthProvider{CertMan: cm}
}

type serverCmd struct {
	ConfigFile  string `name:"config" short:"c" default:"database.yaml" help:"Database config file"`
	Listen      string `default:":8000" help:"Listen address" flag:"listen"`
	MetricsPort int    `default:"9000" help:"Metrics server port" flag:"metrics-port"`

	TLS struct {
		Key  string `default:"/etc/tls/tls.key" help:"TLS key file"`
		Cert string `default:"/etc/tls/tls.crt" help:"TLS certificate file" alias:"crt"`
	} `embed:"" prefix:"tls."`

	JWTKey string `help:"JWT signing key" flag:"jwtkey" env:"JWT_KEY"`

	IdleInitialDelay         time.Duration `name:"idle-initial-delay" default:"3s" help:"First wait an agent uses after an empty batch (1ms to 120s)"`
	PartialBatchPollInterval time.Duration `name:"partial-batch-poll-interval" default:"0s" help:"Least time between GetServers starts after a partial batch (0 to 120s)"`
}

// Validate rejects poll hint settings before the command starts.
func (cfg *serverCmd) Validate() error {
	return server.ValidatePollSettings(cfg.IdleInitialDelay, cfg.PartialBatchPollInterval)
}

type mqconfig struct {
	jwtKey, tlsName string
	host            string
	port            int
}

func (mqcfg *mqconfig) GetMQTTConfig() *checkconfig.MQTTConfig {
	jwttoken, err := jwt.GetToken(mqcfg.jwtKey, mqcfg.tlsName, jwt.KeyTypeServer)
	if err != nil {
		logger.Setup().Error("jwt token", "err", err)
		os.Exit(2)
	}

	return &checkconfig.MQTTConfig{
		Host:   mqcfg.host,
		Port:   mqcfg.port,
		JWT:    []byte(jwttoken),
		Prefix: "",
	}
}

func (cfg *serverCmd) Run(ctx context.Context, root *ApiCmd) error {
	log := logger.FromContext(ctx).With("env", root.DeploymentMode)
	ctx = logger.NewContext(ctx, log)

	log.InfoContext(ctx, "starting monitor-api", "version", version.Version())

	deploymentMode := root.DeploymentMode

	// log.Printf("acfg: %+v", cfg)

	if len(root.DeploymentMode) == 0 {
		return fmt.Errorf("deployment_mode configuration required")
	}

	cm, err := apitls.GetCertman(cfg.TLS.Cert, cfg.TLS.Key)
	if err != nil {
		log.Error("certificate error", "err", err)
		os.Exit(2)
	}

	dbconn, err := ntpdb.OpenDB(ctx, cfg.ConfigFile)
	if err != nil {
		log.Error("database error", "err", err.Error())
		os.Exit(2)
	}
	defer dbconn.Close()

	depEnv := depenv.DeploymentEnvironmentFromString(deploymentMode)
	if depEnv == depenv.DeployUndefined {
		log.Error("unknown deployment mode", "deployment_mode", deploymentMode)
		os.Exit(2)
	}

	scfg := server.Config{
		Listen:                   cfg.Listen,
		CertProvider:             wrapCertMan(cm),
		JWTKey:                   cfg.JWTKey,
		DeploymentEnv:            depEnv,
		IdleInitialDelay:         cfg.IdleInitialDelay,
		PartialBatchPollInterval: cfg.PartialBatchPollInterval,
	}

	tlsName, err := func() (string, error) {
		cert, err := cm.GetCertificate(nil)
		if err != nil {
			return "", fmt.Errorf("certificate error: %w", err)
		}

		parsed, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return "", err
		}

		r := ""

		if parsed == nil {
			log.Warn("could not parse certificate", "cert", parsed)
			return "", fmt.Errorf("no certificate?")
		}

		for _, dnsName := range parsed.DNSNames {
			if len(r) == 0 {
				r = dnsName
			}
			log.Debug("dnsName from cert", "name", dnsName)
		}
		return r, nil
	}()
	if err != nil {
		return err
	}

	ctx = context.WithValue(ctx, sctx.DeploymentEnv, depEnv)

	metricssrv := metricsserver.New()
	version.RegisterMetric("monitorapi", metricssrv.Registry())
	if err := metricssrv.Registry().Register(pgdb.NewPoolCollector(dbconn)); err != nil {
		return fmt.Errorf("register database pool metrics: %w", err)
	}
	go func() {
		if err := metricssrv.ListenAndServe(ctx, cfg.MetricsPort); err != nil {
			log.Error("metrics server error", "err", err)
		}
	}()

	mqcfg := mqconfig{
		tlsName: tlsName,
		host:    "mqtt.ntppool.net",
		port:    1883,
		jwtKey:  cfg.JWTKey,
	}

	mqs, err := mqserver.Setup(log, dbconn, metricssrv.Registry())
	if err != nil {
		return err
	}

	topicPrefix := fmt.Sprintf("/%s/monitors", depEnv.String())

	router := mqs.MQTTRouter(ctx, topicPrefix)

	mq, err := mqttcm.Setup(
		ctx, tlsName,
		"",                           // status channel
		[]string{topicPrefix + "/#"}, // subscriptions
		router, &mqcfg, wrapCertMan(cm), nil,
	)
	if err != nil {
		// Setup only fails on configuration errors (CA pool, TLS auth,
		// broker URL); autopaho retries connection errors itself.
		return fmt.Errorf("mqtt setup: %w", err)
	}

	mqs.SetConnectionManager(mq)

	return services{
		log:        log,
		mq:         mq,
		runMQ:      mqs.Run,
		scfg:       scfg,
		dbconn:     dbconn,
		reg:        metricssrv.Registry(),
		healthPort: 8080,
	}.run(ctx)
}

// mqttConn is the part of the MQTT connection manager services uses.
type mqttConn interface {
	Done() <-chan struct{}
	Disconnect(ctx context.Context) error
}

// services are the long-running parts of monitor-api.
type services struct {
	log        *slog.Logger
	mq         mqttConn
	runMQ      func(context.Context) error
	scfg       server.Config
	dbconn     *pgxpool.Pool
	reg        prometheus.Registerer
	healthPort int
}

// run runs the MQTT handler, the health listener and the API server
// until one fails or ctx ends, then disconnects MQTT.
func (s services) run(ctx context.Context) error {
	log, mq := s.log, s.mq
	g, ctx := errgroup.WithContext(ctx)

	// Also stop when ctx ends: a NewServer or Run error cancels ctx, but
	// mq.Done only closes after the Disconnect below, which waits for g.Wait.
	g.Go(func() error {
		select {
		case <-mq.Done():
			log.Info("mqtt connection done")
		case <-ctx.Done():
		}
		return nil
	})

	g.Go(func() error {
		return s.runMQ(ctx)
	})

	// todo: ctx + errgroup
	go func() {
		if err := health.HealthCheckListener(ctx, s.healthPort, log); err != nil {
			log.Error("health check listener error", "err", err)
		}
	}()

	g.Go(func() error {
		srv, err := server.NewServer(ctx, s.scfg, s.dbconn, s.reg)
		if err != nil {
			log.Error("NewServer() error", "err", err)
			return fmt.Errorf("srv setup: %s", err)
		}
		return srv.Run()
	})

	err := g.Wait()
	if err != nil {
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server error", "err", err)
		} else {
			err = nil
		}
	}

	// ctx is cancelled by now; give the disconnect its own deadline.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := mq.Disconnect(dctx); err != nil {
		log.Error("mqtt disconnect error", "err", err)
	}

	return err
}
