package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rolltop/backend/memlimit"
)

const testMasterKey = "12345678901234567890123456789012"

// testDatabaseURL is a syntactically valid DSN. Nothing here connects; Load
// only parses it.
const testDatabaseURL = "postgres://rolltop:secret@db.example.test:5432/rolltop?sslmode=require"

func TestLoadUsesRolltopDefaults(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL != testDatabaseURL {
		t.Fatalf("database url = %q", cfg.DatabaseURL)
	}
	// 0 is "unset": the store owns the default, and restating it here is what
	// let the two drift apart.
	if cfg.DatabaseMaxConns != 0 {
		t.Fatalf("database max conns = %d, want 0", cfg.DatabaseMaxConns)
	}
	if cfg.DataDir != "/data" {
		t.Fatalf("data dir = %q", cfg.DataDir)
	}
	wantPluginDir, err := filepath.Abs("plugins")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PluginDir != wantPluginDir {
		t.Fatalf("plugin dir = %q", cfg.PluginDir)
	}
}

func TestLoadUsesRolltopPluginDir(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_PLUGIN_DIR", "/rolltop-plugins")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PluginDir != "/rolltop-plugins" {
		t.Fatalf("plugin dir = %q", cfg.PluginDir)
	}
}

func TestLoadValidatesLogLevel(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_LOG_LEVEL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("default log level = %q", cfg.LogLevel)
	}

	t.Setenv("ROLLTOP_LOG_LEVEL", "Debug")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("log level = %q", cfg.LogLevel)
	}

	t.Setenv("ROLLTOP_LOG_LEVEL", "verbose")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for unknown log level")
	}
}

// clearGoogleEnv keeps these tests independent of a developer or CI environment
// that already exports Google settings.
func clearGoogleEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"ROLLTOP_GOOGLE_CLIENT_ID",
		"ROLLTOP_GOOGLE_CLIENT_SECRET",
		"ROLLTOP_GOOGLE_REDIRECT_URLS",
		"ROLLTOP_GOOGLE_SCOPES",
	} {
		t.Setenv(name, "")
	}
}

func TestLoadReadsGoogleSettings(t *testing.T) {
	clearGoogleEnv(t)
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_ID", " client-id ")
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_SECRET", "client-secret")
	t.Setenv("ROLLTOP_GOOGLE_REDIRECT_URLS",
		"https://rolltop.example.test/api/google/callback, http://localhost:8080/api/google/callback\nhttps://rolltop.example.test/api/google/callback")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Google.Configured() || cfg.Google.ClientID != "client-id" {
		t.Fatalf("google config = %+v", cfg.Google)
	}
	if len(cfg.Google.RedirectURLs) != 2 {
		t.Fatalf("redirect URLs = %v, want two deduplicated entries", cfg.Google.RedirectURLs)
	}
}

func TestLoadRejectsHalfAGoogleCredential(t *testing.T) {
	// A typo in one of the two variables otherwise stays invisible until a user
	// clicks Connect and gets a 503.
	clearGoogleEnv(t)
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_ID", "client-id")
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_SECRET", "")
	if _, err := Load(); err == nil {
		t.Fatal("client id without a secret was accepted")
	}
}

func TestLoadRequiresRedirectURLsWhenGoogleIsConfigured(t *testing.T) {
	clearGoogleEnv(t)
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_ID", "client-id")
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_SECRET", "client-secret")
	t.Setenv("ROLLTOP_GOOGLE_REDIRECT_URLS", "")
	if _, err := Load(); err == nil {
		t.Fatal("google credentials without a redirect URI were accepted")
	}
}

func TestLoadRejectsUnusableRedirectURLs(t *testing.T) {
	clearGoogleEnv(t)
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_ID", "client-id")
	t.Setenv("ROLLTOP_GOOGLE_CLIENT_SECRET", "client-secret")
	for _, value := range []string{
		"/api/google/callback",
		"ftp://rolltop.example.test/cb",
		"://nonsense",
		// Right host, wrong path: Google would accept the registration and the
		// flow would then land on a route this server does not serve.
		"https://rolltop.example.test/callback",
	} {
		t.Setenv("ROLLTOP_GOOGLE_REDIRECT_URLS", value)
		if _, err := Load(); err == nil {
			t.Fatalf("redirect URL %q was accepted", value)
		}
	}
}

func TestLoadLeavesGoogleUnconfiguredByDefault(t *testing.T) {
	clearGoogleEnv(t)
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Google.Configured() {
		t.Fatalf("google reported as configured without credentials: %+v", cfg.Google)
	}
}

func TestLoadReadsMemoryLimit(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MemoryLimit != memlimit.DefaultRequest() {
		t.Fatalf("default memory limit = %+v, want %+v", cfg.MemoryLimit, memlimit.DefaultRequest())
	}

	t.Setenv("ROLLTOP_MEMORY_LIMIT", "768MiB")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := (memlimit.Request{Bytes: 768 << 20}); cfg.MemoryLimit != want {
		t.Fatalf("configured memory limit = %+v, want %+v", cfg.MemoryLimit, want)
	}

	t.Setenv("ROLLTOP_MEMORY_LIMIT", "off")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MemoryLimit.Disabled {
		t.Fatalf("disabled memory limit = %+v", cfg.MemoryLimit)
	}

	// A typo in a ceiling is a startup failure, not a silently unbounded heap.
	t.Setenv("ROLLTOP_MEMORY_LIMIT", "lots")
	if _, err := Load(); err == nil {
		t.Fatal("unparsable memory limit was accepted")
	}
}

func TestLoadReadsStartupLockWait(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StartupLockWait != 2*time.Minute {
		t.Fatalf("default startup lock wait = %s, want 2m", cfg.StartupLockWait)
	}

	t.Setenv("ROLLTOP_STARTUP_LOCK_WAIT", "45s")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StartupLockWait != 45*time.Second {
		t.Fatalf("configured startup lock wait = %s, want 45s", cfg.StartupLockWait)
	}

	// Zero is the old behavior: refuse a directory another process still owns.
	t.Setenv("ROLLTOP_STARTUP_LOCK_WAIT", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StartupLockWait != 0 {
		t.Fatalf("disabled startup lock wait = %s, want 0", cfg.StartupLockWait)
	}

	t.Setenv("ROLLTOP_STARTUP_LOCK_WAIT", "-30s")
	if _, err := Load(); err == nil {
		t.Fatal("negative startup lock wait was accepted")
	}
}

// TestLoadRequiresADatabaseURL pins that there is no fallback. A default would
// only turn a missing configuration into a connection error against whatever
// happens to listen on localhost.
func TestLoadRequiresADatabaseURL(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("a missing ROLLTOP_DATABASE_URL was accepted")
	}
}

// TestLoadRejectsADatabaseURLWithoutADatabase covers the DSN that connects
// somewhere else instead of failing: libpq falls back to the role name when the
// database is missing from the connection string.
func TestLoadRejectsADatabaseURLWithoutADatabase(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", "postgres://rolltop:secret@db.example.test:5432")
	_, err := Load()
	if err == nil {
		t.Fatal("a DSN naming no database was accepted")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("the error carries the password: %v", err)
	}
}

func TestLoadReadsDatabasePoolSettings(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	t.Setenv("ROLLTOP_DB_MAX_CONNS", "6")
	t.Setenv("ROLLTOP_DB_CONNECT_TIMEOUT", "45s")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseMaxConns != 6 {
		t.Errorf("max conns = %d, want 6", cfg.DatabaseMaxConns)
	}
	if cfg.DatabaseConnectTimeout != 45*time.Second {
		t.Errorf("connect timeout = %s, want 45s", cfg.DatabaseConnectTimeout)
	}
	t.Setenv("ROLLTOP_DB_MAX_CONNS", "0")
	if _, err := Load(); err == nil {
		t.Error("a pool of zero connections was accepted")
	}

	// Unset means "the store's default", reported as 0 rather than as a copy of
	// that default kept in this package.
	t.Setenv("ROLLTOP_DB_MAX_CONNS", "")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseMaxConns != 0 {
		t.Errorf("max conns with the variable unset = %d, want 0 (defer to the store)", cfg.DatabaseMaxConns)
	}
}

func TestLoadReadsShutdownTimeout(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Fatalf("default shutdown timeout = %s, want 10s", cfg.ShutdownTimeout)
	}

	t.Setenv("ROLLTOP_SHUTDOWN_TIMEOUT", "45s")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownTimeout != 45*time.Second {
		t.Fatalf("configured shutdown timeout = %s, want 45s", cfg.ShutdownTimeout)
	}

	// A budget with nothing to divide would skip the closes it exists to make
	// room for, so it is refused rather than clamped.
	for _, value := range []string{"0", "-5s", "500ms"} {
		t.Setenv("ROLLTOP_SHUTDOWN_TIMEOUT", value)
		if _, err := Load(); err == nil {
			t.Fatalf("shutdown timeout %q was accepted", value)
		}
	}
}

// TestLoadReadsBreakInstanceLock covers the escape hatch a refused start points
// an operator at. Off unless asked for: it turns the single-server guard off
// for one start, and the damage it guards against is silent.
func TestLoadReadsBreakInstanceLock(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BreakInstanceLock {
		t.Fatal("the single-server guard defaults to being breakable")
	}

	t.Setenv("ROLLTOP_BREAK_INSTANCE_LOCK", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.BreakInstanceLock {
		t.Fatal("the override was set and not read")
	}

	// A typo here would otherwise read as "off" and leave the operator with the
	// same refused start and no idea why the override did nothing.
	t.Setenv("ROLLTOP_BREAK_INSTANCE_LOCK", "yes please")
	if _, err := Load(); err == nil {
		t.Fatal("an unparsable override was accepted")
	}
}

func clearMicrosoftEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"ROLLTOP_MICROSOFT_CLIENT_ID",
		"ROLLTOP_MICROSOFT_CLIENT_SECRET",
		"ROLLTOP_MICROSOFT_TENANT",
		"ROLLTOP_MICROSOFT_REDIRECT_URLS",
		"ROLLTOP_MICROSOFT_SCOPES",
	} {
		t.Setenv(name, "")
	}
}

func TestLoadReadsMicrosoftSettings(t *testing.T) {
	clearGoogleEnv(t)
	clearMicrosoftEnv(t)
	t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
	t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Microsoft.Configured() {
		t.Fatalf("microsoft reported as configured without credentials: %+v", cfg.Microsoft)
	}

	t.Setenv("ROLLTOP_MICROSOFT_CLIENT_ID", "app-id")
	t.Setenv("ROLLTOP_MICROSOFT_CLIENT_SECRET", "app-secret")
	t.Setenv("ROLLTOP_MICROSOFT_TENANT", "contoso.onmicrosoft.com")
	t.Setenv("ROLLTOP_MICROSOFT_REDIRECT_URLS", "https://rolltop.example.test/api/microsoft/callback")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Microsoft.Configured() || cfg.Microsoft.Tenant != "contoso.onmicrosoft.com" || len(cfg.Microsoft.RedirectURLs) != 1 {
		t.Fatalf("microsoft config = %+v", cfg.Microsoft)
	}
}

func TestLoadRejectsAnUnusableMicrosoftConfiguration(t *testing.T) {
	clearGoogleEnv(t)
	for name, values := range map[string]map[string]string{
		"half a credential": {"ROLLTOP_MICROSOFT_CLIENT_ID": "app-id"},
		"no redirect URL": {
			"ROLLTOP_MICROSOFT_CLIENT_ID": "app-id", "ROLLTOP_MICROSOFT_CLIENT_SECRET": "secret",
		},
		"wrong callback path": {
			"ROLLTOP_MICROSOFT_CLIENT_ID": "app-id", "ROLLTOP_MICROSOFT_CLIENT_SECRET": "secret",
			"ROLLTOP_MICROSOFT_REDIRECT_URLS": "https://rolltop.example.test/api/google/callback",
		},
		"a tenant that is a URL": {
			"ROLLTOP_MICROSOFT_CLIENT_ID": "app-id", "ROLLTOP_MICROSOFT_CLIENT_SECRET": "secret",
			"ROLLTOP_MICROSOFT_REDIRECT_URLS": "https://rolltop.example.test/api/microsoft/callback",
			"ROLLTOP_MICROSOFT_TENANT":        "https://login.microsoftonline.com/common",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearMicrosoftEnv(t)
			t.Setenv("ROLLTOP_MASTER_KEY", testMasterKey)
			t.Setenv("ROLLTOP_DATABASE_URL", testDatabaseURL)
			for key, value := range values {
				t.Setenv(key, value)
			}
			if _, err := Load(); err == nil {
				t.Fatal("the configuration was accepted")
			}
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	prefixes, err := parseTrustedProxies(" 203.0.113.4, 10.1.2.3/8 ,private,")
	if err != nil {
		t.Fatal(err)
	}
	if len(prefixes) != 2+len(privateProxyNetworks) || prefixes[0].String() != "203.0.113.4/32" || prefixes[1].String() != "10.0.0.0/8" {
		t.Fatalf("prefixes = %v", prefixes)
	}
	if none, err := parseTrustedProxies(""); err != nil || len(none) != 0 {
		t.Fatalf("empty = %v, %v", none, err)
	}
	if _, err := parseTrustedProxies("proxy.example.test"); err == nil {
		t.Fatal("a host name was accepted")
	}
}
