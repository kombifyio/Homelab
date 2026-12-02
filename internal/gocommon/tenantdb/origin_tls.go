package tenantdb

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TLSTermination identifies where a direct TCP Postgres connection ends TLS.
type TLSTermination string

const (
	TLSBackend TLSTermination = "backend"
	TLSProxy   TLSTermination = "proxy"
)

// RequireOriginTLS installs a per-connection check on a freshly parsed pgx
// config, including configs used by pgxpool and stdlib. The DSN must name a
// single trusted host and explicitly set sslmode=verify-full. Proxy mode uses
// sslrootcert=system; backend mode requires a caller-admitted CA file and a
// positive pg_stat_ssl readback. Empty mode selects proxy for PlanetScale and
// backend otherwise. This checks the direct TLS peer, not a tunnel's origin.
func RequireOriginTLS(config *pgx.ConnConfig, mode TLSTermination) error {
	if config == nil {
		return errors.New("Postgres origin TLS requires a connection config")
	}
	dsn, err := url.Parse(config.ConnString())
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") {
		return errors.New("Postgres origin TLS requires a URL DSN")
	}
	host := dsn.Hostname()
	options, err := url.ParseQuery(dsn.RawQuery)
	if err != nil || host == "" || strings.Contains(dsn.Host, ",") || dsn.Fragment != "" ||
		len(options["host"]) != 0 || len(options["ssl"]) != 0 || len(options["sslmode"]) != 1 ||
		options.Get("sslmode") != "verify-full" || len(options["sslrootcert"]) != 1 {
		return errors.New("Postgres origin TLS requires a single host and explicit verify-full with a CA source")
	}
	providerHost := strings.TrimSuffix(strings.ToLower(host), ".")
	planetScale := strings.HasSuffix(providerHost, ".pg.psdb.cloud")
	clickHouse := strings.HasSuffix(providerHost, ".pg.clickhouse.cloud")
	if mode == "" {
		mode = TLSBackend
		if planetScale {
			mode = TLSProxy
		}
	}
	if (mode != TLSProxy && mode != TLSBackend) || (planetScale && mode != TLSProxy) || (clickHouse && mode != TLSBackend) {
		return errors.New("Postgres origin TLS termination refused")
	}
	tlsConfig := config.TLSConfig
	if config.Host != host || len(config.Fallbacks) != 0 || tlsConfig == nil ||
		tlsConfig.InsecureSkipVerify || tlsConfig.ServerName != host || tlsConfig.RootCAs == nil {
		return errors.New("Postgres origin TLS requires hostname verification with no fallback")
	}
	ca := options.Get("sslrootcert")
	if mode == TLSProxy {
		roots, err := x509.SystemCertPool()
		if ca != "system" || err != nil || !roots.Equal(tlsConfig.RootCAs) {
			return errors.New("Postgres proxy TLS requires system roots")
		}
	} else if ca == "" || ca == "system" {
		return errors.New("Postgres backend TLS requires an explicit CA file")
	}

	previous := config.Config.AfterConnect
	config.Config.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		if err := verifyOriginTLS(conn.Conn(), host); err != nil {
			return err
		}
		if mode == TLSBackend {
			result := conn.ExecParams(ctx, `SELECT ssl FROM pg_catalog.pg_stat_ssl WHERE pid=pg_catalog.pg_backend_pid()`, nil, nil, nil, nil).Read()
			if result.Err != nil || len(result.Rows) != 1 || len(result.Rows[0]) != 1 || string(result.Rows[0][0]) != "t" {
				return errors.New("Postgres backend TLS readback refused")
			}
		}
		if previous != nil {
			return previous(ctx, conn)
		}
		return nil
	}
	return nil
}

func verifyOriginTLS(conn net.Conn, host string) error {
	secure, ok := conn.(*tls.Conn)
	if !ok {
		return errors.New("Postgres origin connection is not TLS")
	}
	state := secure.ConnectionState()
	if !state.HandshakeComplete || len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 ||
		state.VerifiedChains[0][0].VerifyHostname(host) != nil {
		return errors.New("Postgres origin TLS handshake or hostname not verified")
	}
	return nil
}
