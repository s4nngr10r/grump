package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"gopkg.in/yaml.v3"

	"grump/internal/credential"
	"grump/internal/httpapi"
	"grump/internal/ledger"
	"grump/internal/x402"
)

func endpoint(value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return errors.New("endpoint must use HTTPS or loopback HTTP")
	}
	return nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func serve(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	var policy ledger.Policy
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err = decoder.Decode(&policy); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("expected exactly one YAML document")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(12)
	db.SetMaxIdleConns(12)
	boot, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var agents map[string]string
	if err = json.Unmarshal([]byte(os.Getenv("GRUMP_AGENTS")), &agents); err != nil {
		return errors.New("GRUMP_AGENTS must map agent scope names to bearer credentials")
	}
	signerURL, rpcURL := os.Getenv("GRUMP_SIGNER_URL"), os.Getenv("GRUMP_RPC_URL")
	for _, v := range []string{signerURL, rpcURL} {
		if v != "" {
			if err := endpoint(v); err != nil {
				return err
			}
		}
	}
	operator := os.Getenv("GRUMP_OPERATOR")
	signer, err := configuredSigner(signerURL, os.Getenv("GRUMP_SIGNER_TOKEN"), rpcURL, operator, agents)
	if err != nil {
		return err
	}
	if signer != nil {
		var privileged bool
		err := db.QueryRowContext(boot, `SELECT EXISTS (SELECT FROM pg_roles WHERE
			(rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls OR
			 rolname IN ('pg_execute_server_program','pg_read_server_files','pg_write_server_files'))
			AND pg_has_role(current_user, oid, 'MEMBER'))`).Scan(&privileged)
		if err != nil {
			return err
		}
		if privileged {
			return errors.New("signing requires a non-administrative database role")
		}
	}
	store, err := ledger.Open(boot, db, policy)
	if err != nil {
		return err
	}
	api := httpapi.API{Store: store, Agents: agents, Operator: operator, Signer: signer, Chain: x402.RPC{URL: rpcURL}}
	newServer := func(addr string, handler http.Handler) *http.Server {
		return &http.Server{Addr: addr, Handler: http.TimeoutHandler(handler, 35*time.Second, "request timed out"),
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second}
	}
	addr := env("GRUMP_LISTEN", "127.0.0.1:8080")
	var servers []*http.Server
	if operatorAddr := os.Getenv("GRUMP_OPERATOR_LISTEN"); operatorAddr != "" {
		host, _, err := net.SplitHostPort(operatorAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("operator listener must bind to a loopback IP")
		}
		agent, operator, err := api.Handlers()
		if err != nil {
			return err
		}
		servers = []*http.Server{newServer(addr, agent), newServer(operatorAddr, operator)}
	} else {
		handler, err := api.Handler()
		if err != nil {
			return err
		}
		servers = []*http.Server{newServer(addr, handler)}
	}
	listeners := make([]net.Listener, 0, len(servers))
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			return err
		}
		defer listener.Close()
		listeners = append(listeners, listener)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go store.RunVelocityCleanup(ctx)
	if rpcURL != "" {
		go store.RunReconciler(ctx, api.Chain)
	}
	exits := make(chan error, len(servers))
	for i, server := range servers {
		log.Printf("grump listening on %s", server.Addr)
		go func() { exits <- server.Serve(listeners[i]) }()
	}
	var result error
	select {
	case <-ctx.Done():
	case result = <-exits:
		if errors.Is(result, http.ErrServerClosed) {
			result = nil
		}
	}
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	for _, server := range servers {
		result = errors.Join(result, server.Shutdown(shutdown))
	}
	return result
}

func configuredSigner(url, key, rpc, operator string, agents map[string]string) (ledger.Signer, error) {
	if url == "" {
		return nil, nil
	}
	if rpc == "" {
		return nil, errors.New("signing requires GRUMP_RPC_URL")
	}
	if !credential.Private(key) || !credential.Private(operator) || key == operator {
		return nil, errors.New("signing requires distinct private signer and operator credentials")
	}
	for _, agent := range agents {
		if !credential.Private(agent) || agent == key {
			return nil, errors.New("signing requires private agent credentials distinct from the signer")
		}
	}
	return x402.RemoteSigner{URL: url, Token: key}, nil
}
