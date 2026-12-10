package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"
)

// authRevalidateTimeout bounds the read-only keepalive revalidation query so a
// stalled database cannot pin a stream goroutine.
//
// It is deliberately far below the DSN's busy_timeout (10s): openDB keeps the
// pool at a single connection (SetMaxOpenConns(1)), so a stalled query on that
// connection makes every other statement — including this revalidation — queue
// behind it. At 500ms the query is canceled and classified authTransient long
// before busy_timeout could turn it into a multi-second stall. Raising this
// value reintroduces head-of-line blocking for every SSE keepalive.
const authRevalidateTimeout = 500 * time.Millisecond

type server struct {
	broker    *Broker
	sessions  *SessionManager
	webhooks  *webhookStore
	log       *slog.Logger
	staticDir string

	newBridge func(offerSDP string, log *slog.Logger) (*Bridge, string, error)

	// webhookAllowHosts, when non-empty, restricts webhook registration and
	// delivery to these exact hostnames (case-insensitive, any port).
	webhookAllowHosts []string

	auth           *authStore
	audit          *auditWriter
	authDisabled   bool
	adminUser      string
	adminPass      string
	sessionTTL     time.Duration
	allowedOrigins []string
	cookieSecure   bool
	trustProxy     bool
	dbPath         string

	// dummyHash is a bcrypt hash at bcryptCost generated once at startup. Login
	// compares unknown usernames against it so the failure path costs the same
	// as a real comparison (no timing oracle for username enumeration).
	dummyHash []byte

	loginMu        sync.Mutex
	loginAttempts  map[string]*loginAttempt
	lastLoginPrune time.Time

	// keyCreateMu guards a limiter dedicated to API-key creation. It is
	// deliberately separate from loginAttempts (user+scope buckets, not
	// client-IP buckets) so key issuance cannot consume or reuse a login slot.
	keyCreateMu        sync.Mutex
	keyCreates         map[string]*keyCreateAttempt
	lastKeyCreatePrune time.Time

	// authFailMu guards the per-IP cap on auth_failed audit rows.
	authFailMu        sync.Mutex
	authFailCounts    map[string]*failedAuthWindow
	lastAuthFailPrune time.Time

	// sseTicketMu guards sseTickets, the one-time tickets used to authenticate
	// GET /api/events without exposing a long-lived session token in the URL.
	sseTicketMu        sync.Mutex
	sseTickets         map[string]*sseTicket
	lastSSETicketPrune time.Time

	// clock returns the current time. Production leaves it nil (time.Now);
	// tests advance it to model a ticket expiring during principal
	// revalidation, between the first expiry check and the claim.
	clock func() time.Time
}

// currentTime is the single clock used by the ticket consume path so an
// expiry that happens during revalidation is observed before the ticket is
// marked used.
func (s *server) currentTime() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// serverOptions configures newServer. The zero value is safe: AdminUser
// defaults to "admin", SessionTTL to 24h and authentication stays enabled.
// CookieSecure defaults to false here (dev-friendly for direct construction);
// the CLI passes its own default of true.
type serverOptions struct {
	DBPath            string
	StaticDir         string
	MaxCalls          int
	MaxTotalCalls     int
	WebhookAllowHosts []string
	AdminUser         string
	AdminPass         string
	SessionTTL        time.Duration
	AllowedOrigins    []string
	AuthDisabled      bool
	CookieSecure      bool
	TrustProxy        bool
}

func openDB(dbPath string) (*sql.DB, error) {
	dsn := "file:" + dbPath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// revalidatePrincipalVerdict is the read-only keepalive revalidation used by
// the SSE broker. A missing, revoked or expired principal is definitively
// authInvalid; any other lookup failure (timeout, busy database, scan error)
// is authTransient so a brief outage does not tear down every live stream. A
// nil store cannot occur in production but is treated as transient to avoid a
// revalidation storm.
func revalidatePrincipalVerdict(auth *authStore, sessionID, keyID string) authVerdict {
	return revalidatePrincipalVerdictTimeout(auth, sessionID, keyID, authRevalidateTimeout)
}

// revalidatePrincipalVerdictTimeout is revalidatePrincipalVerdict with an
// explicit deadline. The single-use SSE ticket path uses a slightly larger
// budget than the keepalive because it runs once per connect rather than once
// per tick.
func revalidatePrincipalVerdictTimeout(auth *authStore, sessionID, keyID string, timeout time.Duration) authVerdict {
	if auth == nil {
		return authTransient
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	switch {
	case sessionID != "":
		var revoked int
		var expiresAt int64
		err := auth.db.QueryRowContext(ctx,
			`SELECT revoked, expires_at FROM sessions_auth WHERE id = ?`, sessionID).
			Scan(&revoked, &expiresAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return authInvalid
		case err != nil:
			return authTransient
		case revoked != 0 || expiresAt <= time.Now().UnixMilli():
			return authInvalid
		default:
			return authValid
		}
	case keyID != "":
		var revoked int
		err := auth.db.QueryRowContext(ctx,
			`SELECT revoked FROM api_keys WHERE id = ?`, keyID).Scan(&revoked)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return authInvalid
		case err != nil:
			return authTransient
		case revoked != 0:
			return authInvalid
		default:
			return authValid
		}
	default:
		return authInvalid
	}
}

func newServer(ctx context.Context, opts serverOptions, log *slog.Logger) (*server, error) {
	// bcrypt silently ignores everything past 72 bytes; reject early instead of
	// bootstrapping an account whose effective password differs from the input.
	if len(opts.AdminPass) > 72 {
		return nil, fmt.Errorf("WACALLS_ADMIN_PASSWORD is %d bytes; bcrypt accepts at most 72", len(opts.AdminPass))
	}
	db, err := openDB(opts.DBPath)
	if err != nil {
		return nil, err
	}
	container := sqlstore.NewWithDB(db, "sqlite3", waLog.Noop)
	if err := container.Upgrade(ctx); err != nil {
		return nil, err
	}
	store, err := newSessionStore(ctx, db)
	if err != nil {
		return nil, err
	}

	waLogger := waLog.Noop
	if log.Enabled(ctx, slog.LevelDebug) {
		waLogger = waLog.Stdout("WA", "INFO", true)
	}

	whStore, err := newWebhookStore(ctx, db)
	if err != nil {
		return nil, err
	}

	auth, err := newAuthStore(ctx, db, log)
	if err != nil {
		return nil, err
	}
	audit := newAuditWriter(ctx, auth, log)
	// Retention is enforced once at startup, best-effort: a failure must not
	// prevent the server from accepting traffic.
	if err := auth.pruneAudit(ctx, time.Now().Add(-auditRetention).UnixMilli()); err != nil {
		log.Warn("audit retention purge failed", "err", err)
	}

	broker := NewBroker()
	// Global admission cap from main: reject new calls once the total across
	// all sessions reaches MaxTotalCalls (0 = unlimited).
	broker.SetMaxTotalCalls(opts.MaxTotalCalls)
	// SSE keepalive revalidation is read-only: a definitively invalid principal
	// closes the stream, while a transient lookup failure keeps it open for up
	// to maxTransientKeepalives (3) consecutive ticks (see authVerdict).
	broker.authCheck = func(sessionID, keyID string) authVerdict {
		return revalidatePrincipalVerdict(auth, sessionID, keyID)
	}
	broker.StartRevocations(ctx)
	worker := newWebhookWorker(whStore, log, opts.WebhookAllowHosts)
	broker.Dispatcher = worker
	worker.Start(ctx, 5)
	mgr := newSessionManager(ctx, container, broker, store, waLogger, log, opts.MaxCalls)
	// Session deletion and scoped-key revocation share one DB transaction.
	// Directly constructed managers (tests) keep the legacy best-effort delete.
	mgr.deleteSessionTx = auth.deleteSessionAndRevokeKeys
	broker.SnapshotFn = mgr.snapshotEvents

	// Generate the timing-parity dummy hash once. Doing it per request would
	// add a full bcrypt work factor to every login; doing it at a lower cost
	// than bcryptCost leaks username existence through response time.
	dummyHash, err := bcrypt.GenerateFromPassword([]byte(dummyPasswordPlaintext), bcryptCost)
	if err != nil {
		log.Warn("dummy password hash generation failed; using static fallback", "err", err)
		dummyHash = []byte(dummyPasswordHash)
	}

	adminUser := opts.AdminUser
	if adminUser == "" {
		adminUser = "admin"
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}

	s := &server{
		broker:            broker,
		sessions:          mgr,
		webhooks:          whStore,
		log:               log,
		staticDir:         opts.StaticDir,
		webhookAllowHosts: opts.WebhookAllowHosts,
		auth:              auth,
		audit:             audit,
		authDisabled:      opts.AuthDisabled,
		adminUser:         adminUser,
		adminPass:         opts.AdminPass,
		sessionTTL:        ttl,
		allowedOrigins:    opts.AllowedOrigins,
		cookieSecure:      opts.CookieSecure,
		trustProxy:        opts.TrustProxy,
		dbPath:            opts.DBPath,
		dummyHash:         dummyHash,
		sseTickets:        make(map[string]*sseTicket),
	}
	if !opts.CookieSecure {
		log.Warn("cookie-secure disabled: session cookies may travel over plain HTTP",
			"note", "enable -cookie-secure in production; direct TLS or a trusted HTTPS proxy still marks cookies Secure")
	}
	if opts.AuthDisabled {
		log.Warn("authentication disabled", "note", "-auth-disabled: every /api route is open")
		// No admin bootstrap and no password file in dev mode. A synthetic
		// "dev" user row is still required because api_keys.user_id is a
		// foreign key; it has no usable password.
		if err := s.ensureDevUser(ctx); err != nil {
			return nil, err
		}
	} else {
		if err := s.bootstrapAdmin(ctx); err != nil {
			return nil, err
		}
		// The plaintext bootstrap password is no longer needed: the admin row
		// holds only its bcrypt hash. Dropping it here keeps the secret from
		// living in memory for the whole process lifetime.
		s.adminPass = ""
		// Keys minted while authentication was disabled belong to the synthetic
		// dev principal. Revoke them so turning auth back on cannot grant a
		// pre-provisioned credential admin access.
		if n, err := s.auth.revokeApiKeysByUser(ctx, "dev"); err != nil {
			log.Warn("revoke dev api keys failed", "err", err)
		} else if n > 0 {
			log.Warn("revoked api keys owned by the dev user", "count", n)
		}
	}
	// The merged HTTP API (and its tests) create bridges through this hook;
	// without it the WebRTC answer endpoint would call a nil function.
	s.newBridge = NewBridge
	s.runAuditRetention(ctx)
	return s, nil
}

// ensureDevUser inserts the synthetic principal used by -auth-disabled. The
// generated password is discarded: the account cannot be logged into.
func (s *server) ensureDevUser(ctx context.Context) error {
	pass, err := generatePassword(32)
	if err != nil {
		return err
	}
	if _, err := s.auth.insertUserIfAbsent(ctx, "dev", "dev", []byte(pass), "admin", time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("auth-disabled: create dev user: %w", err)
	}
	return nil
}

// errEmptyDatabaseNoAdminPassword is returned at startup when the users table
// is empty and no bootstrap password was supplied. The message is part of the
// operator-facing contract and is asserted verbatim by the PR test.
var errEmptyDatabaseNoAdminPassword = errors.New(
	"Banco de dados vazio. Forneça a variável de ambiente WACALLS_ADMIN_PASSWORD com a senha do admin inicial.")

// bootstrapAdmin guarantees at least one admin account exists. It counts
// admins, not users: a legacy operator row must not lock the operator out by
// making bootstrap believe the server is provisioned.
//
// The password must come from WACALLS_ADMIN_PASSWORD: no password is ever
// generated or written to disk. An existing admin row is reused as-is — its
// password is never replaced. If the configured username is taken by a
// non-admin, that row is explicitly promoted and its password reset from the
// same environment secret. The insert stays idempotent (ON CONFLICT(username)
// DO NOTHING) so concurrent boots converge instead of racing.
func (s *server) bootstrapAdmin(ctx context.Context) error {
	n, err := s.auth.countAdmins(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if s.adminPass == "" {
		return errEmptyDatabaseNoAdminPassword
	}

	id, err := newSessionID()
	if err != nil {
		return err
	}
	inserted, err := s.auth.insertUserIfAbsent(ctx, id, s.adminUser, []byte(s.adminPass), "admin", time.Now().UnixMilli())
	if err != nil {
		return err
	}
	promoted := false
	if !inserted {
		// The username is taken. With zero admins it can only be a legacy
		// non-admin row; promote it so WACALLS_ADMIN_PASSWORD actually grants
		// administrative access instead of leaving the server unmanageable.
		promoted, err = s.auth.promoteToAdminWithPassword(ctx, s.adminUser, []byte(s.adminPass))
		if err != nil {
			return err
		}
		if !promoted {
			// Lost the bootstrap race: another instance created an admin.
			s.log.Info("admin user already exists; bootstrap skipped", "username", s.adminUser)
			return nil
		}
	}

	// Re-check the invariant, not just the row count: a successful insert or
	// promotion must leave at least one admin.
	if n, err = s.auth.countAdmins(ctx); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("bootstrap: admin user was not persisted")
	}

	if promoted {
		s.log.Info("existing user promoted to admin", "username", s.adminUser)
	} else {
		s.log.Info("admin user created", "username", s.adminUser)
	}
	return nil
}
