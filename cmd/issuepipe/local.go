// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/connect"
	"github.com/marcelocantos/issuepipe/internal/relay"
	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/webhook"
)

// localConfig is the laptop daemon's configuration, from the environment.
type localConfig struct {
	Home      string
	Listen    string
	TokenFile string
	Repos     map[int64]struct{}
	Project   string
	Database  string
	// Connect (POST /v1/connect) is enabled when IngestURL is set.
	IngestURL  string
	ReposFile  string
	SecretName string
	// GitHubTokenCmd prints a GitHub token with admin on the repositories
	// being connected (default "gh auth token").
	GitHubTokenCmd string
}

const (
	defaultLocalListen = "127.0.0.1:18761"
	localTokenBytes    = 32
)

func localConfigFromEnv() (localConfig, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return localConfig{}, err
	}
	c := localConfig{
		Home:      envOr("ISSUEPIPE_HOME", filepath.Join(home, ".local", "share", "issuepipe")),
		Listen:    envOr("ISSUEPIPE_LISTEN", defaultLocalListen),
		TokenFile: envOr("ISSUEPIPE_TOKEN_FILE", filepath.Join(home, ".config", "issuepipe", "local-token")),
		Project:   os.Getenv("ISSUEPIPE_GCP_PROJECT"),
		Database:  envOr("ISSUEPIPE_FIRESTORE_DB", "issuepipe"),
		Repos:     map[int64]struct{}{},

		IngestURL:      os.Getenv("ISSUEPIPE_INGEST_URL"),
		ReposFile:      envOr("ISSUEPIPE_REPOS_FILE", filepath.Join(home, ".config", "issuepipe", "repos.json")),
		SecretName:     envOr("ISSUEPIPE_SECRET_NAME", "issuepipe-webhook-secret"),
		GitHubTokenCmd: envOr("ISSUEPIPE_GH_TOKEN_CMD", "gh auth token"),
	}
	if c.Project == "" {
		return c, errors.New("ISSUEPIPE_GCP_PROJECT is required")
	}
	for _, f := range strings.Split(os.Getenv("ISSUEPIPE_REPOS"), ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil || id <= 0 {
			return c, fmt.Errorf("ISSUEPIPE_REPOS: %q is not a repository id", f)
		}
		c.Repos[id] = struct{}{}
	}
	if !strings.HasPrefix(c.Listen, "127.0.0.1:") && !strings.HasPrefix(c.Listen, "localhost:") && !strings.HasPrefix(c.Listen, "[::1]:") {
		return c, fmt.Errorf("ISSUEPIPE_LISTEN %q must be a loopback address", c.Listen)
	}
	return c, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadOrCreateToken returns the local bearer token, creating the file
// (0600, in a 0700 directory) on first run. The value is never logged.
func loadOrCreateToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		info, statErr := os.Stat(path)
		if statErr != nil {
			return "", statErr
		}
		if info.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("%s is readable by others (mode %v); chmod 600 it", path, info.Mode().Perm())
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return "", fmt.Errorf("%s is empty", path)
		}
		return tok, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	raw := make([]byte, localTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(tok + "\n"); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	log.Printf("local: created token file %s", path)
	return tok, nil
}

// localSink applies relayed deliveries to the catalog and logs them.
type localSink struct {
	cat    *store.Catalog
	events *store.EventLog
}

func (s *localSink) Seen(id string) (bool, error) { return s.events.Seen(id) }

func (s *localSink) Cursor() (time.Time, error) { return s.events.Cursor() }

func (s *localSink) Apply(ctx context.Context, d relay.Delivery, body []byte) error {
	res, err := webhook.Apply(s.cat, d.Event, body, time.Now().UTC().Format(time.RFC3339))
	switch {
	case errors.Is(err, webhook.ErrBadPayload):
		// Logged, so the raw event is kept, but nothing to apply.
		log.Printf("local: delivery %s (%s): %v", d.DeliveryID, d.Event, err)
	case err != nil:
		return err
	}
	if err := s.events.Record(store.LoggedEvent{
		DeliveryID: d.DeliveryID,
		Event:      d.Event,
		Action:     d.Action,
		RepoID:     d.RepoID,
		Repo:       d.Repo,
		ReceivedAt: d.ReceivedAt,
		BodyGzip:   d.BodyGzip,
	}); err != nil {
		return fmt.Errorf("log delivery: %w", err)
	}
	log.Printf("local: %s %s %s repo=%s handled=%v changed=%v", d.DeliveryID, d.Event, d.Action, d.Repo, res.Handled, res.Changed)
	return nil
}

// runLocal is `issuepipe local`: follow the cloud relay into a local store
// and serve the /v1 export on loopback.
func runLocal() error {
	cfg, err := localConfigFromEnv()
	if err != nil {
		return err
	}
	token, err := loadOrCreateToken(cfg.TokenFile)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		return err
	}
	cat, err := store.OpenCatalog(filepath.Join(cfg.Home, "repos"))
	if err != nil {
		return err
	}
	defer cat.Close()
	events, err := store.OpenEventLog(filepath.Join(cfg.Home, "events.db"))
	if err != nil {
		return err
	}
	defer events.Close()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	client, err := firestore.NewClientWithDatabase(ctx, cfg.Project, cfg.Database)
	if err != nil {
		return fmt.Errorf("firestore: %w", err)
	}
	defer client.Close()

	repos, err := connect.OpenRepoSet(cfg.ReposFile, cfg.Repos)
	if err != nil {
		return fmt.Errorf("repos: %w", err)
	}
	local := &api.LocalAuth{Token: token, Repos: repos.Snapshot}
	if cfg.IngestURL != "" {
		sm, err := secretmanager.NewClient(ctx)
		if err != nil {
			return fmt.Errorf("secret manager: %w", err)
		}
		defer sm.Close()
		local.Connector = &connector{linker: newLinker(cfg, cat, repos, sm)}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.Handle("/v1/", &api.Handler{Catalog: cat, Local: local})
	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Printf("local: serving %s (home=%s, %d repos readable, connect=%v, project=%s database=%s)",
		cfg.Listen, cfg.Home, len(repos.Snapshot()), local.Connector != nil, cfg.Project, cfg.Database)

	listenDone := make(chan error, 1)
	go func() {
		listenDone <- (&relay.Listener{Client: client, Local: &localSink{cat: cat, events: events}}).Run(ctx)
	}()

	select {
	case err := <-serveErr:
		cancel()
		<-listenDone
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	<-listenDone
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	_ = srv.Shutdown(shutdown)
	return nil
}

// newLinker assembles connect.Linker from the daemon's pieces.
func newLinker(cfg localConfig, cat *store.Catalog, repos *connect.RepoSet, sm *secretmanager.Client) *connect.Linker {
	token := func(ctx context.Context) (string, error) {
		f := strings.Fields(cfg.GitHubTokenCmd)
		if len(f) == 0 {
			return "", errors.New("ISSUEPIPE_GH_TOKEN_CMD is empty")
		}
		out, err := exec.CommandContext(ctx, f[0], f[1:]...).Output()
		if err != nil {
			return "", fmt.Errorf("%s: %w", cfg.GitHubTokenCmd, err)
		}
		tok := strings.TrimSpace(string(out))
		if tok == "" {
			return "", fmt.Errorf("%s printed no token", cfg.GitHubTokenCmd)
		}
		return tok, nil
	}
	return &connect.Linker{
		GitHub:    &connect.GitHub{Token: token},
		IngestURL: cfg.IngestURL,
		Secret: func(ctx context.Context) (string, error) {
			v, err := sm.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
				Name: fmt.Sprintf("projects/%s/secrets/%s/versions/latest", cfg.Project, cfg.SecretName),
			})
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(v.GetPayload().GetData())), nil
		},
		Repos: repos,
		Backfill: func(ctx context.Context, repoID int64) error {
			r := &backfill.Runner{Catalog: cat, Lister: &backfill.GitHubAppClient{
				Token: func(ctx context.Context, _ int64) (string, error) { return token(ctx) },
			}}
			return r.RunRepo(ctx, repoID)
		},
		Revision: func(repoID int64) (int64, error) {
			repo, err := cat.Lookup(repoID)
			if errors.Is(err, store.ErrNoRepo) {
				return 0, nil
			}
			if err != nil {
				return 0, err
			}
			return repo.Revision()
		},
	}
}

// connector adapts connect.Linker to api.Connector, mapping its errors to
// HTTP statuses.
type connector struct{ linker *connect.Linker }

func (c *connector) Connect(ctx context.Context, repo string) (any, error) {
	res, err := c.linker.Connect(ctx, repo)
	switch {
	case errors.Is(err, connect.ErrBadRepo):
		return nil, &api.ConnectError{Status: http.StatusBadRequest, Err: err}
	case errors.Is(err, connect.ErrNotFound):
		return nil, &api.ConnectError{Status: http.StatusNotFound, Err: err}
	case errors.Is(err, connect.ErrNotAdmin):
		return nil, &api.ConnectError{Status: http.StatusForbidden, Err: err}
	case err != nil:
		return nil, err
	}
	log.Printf("local: connected %s (id %d): hook %s, revision %d", res.Repo, res.RepoID, res.Hook, res.Revision)
	return res, nil
}

// runConnect is `issuepipe connect owner/name`: ask the running daemon to
// connect a repository.
func runConnect(repo string) error {
	// Only the daemon's address and token are needed here; the daemon
	// itself holds the GCP and GitHub configuration.
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg := localConfig{
		Listen:    envOr("ISSUEPIPE_LISTEN", defaultLocalListen),
		TokenFile: envOr("ISSUEPIPE_TOKEN_FILE", filepath.Join(home, ".config", "issuepipe", "local-token")),
	}
	b, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return fmt.Errorf("token file: %w", err)
	}
	body, err := json.Marshal(map[string]string{"repo": repo})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+cfg.Listen+"/v1/connect", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(b)))
	req.Header.Set("Content-Type", "application/json")
	const connectTimeout = 5 * time.Minute
	resp, err := (&http.Client{Timeout: connectTimeout}).Do(req)
	if err != nil {
		return fmt.Errorf("is issuepipe local running? %w", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("connect %s: %d %s", repo, resp.StatusCode, strings.TrimSpace(string(out)))
	}
	fmt.Print(string(out))
	return nil
}
