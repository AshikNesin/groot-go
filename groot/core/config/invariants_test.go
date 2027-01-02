package config

// Implicit invariants of package config, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it) and
// PROPERTY fuzzes (evidence).

import (
	"net/netip"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const invGoodSecret = "0123456789abcdef0123456789abcdef" // 32 characters

// Invariant: an environment is accepted only with a known mode and a
// JWT secret of at least 32 characters, and production never starts on a
// missing or development secret or admin key; a blank value is an unset
// one. EXHAUSTIVE over 7 modes x 7 secrets x 5 admin keys (245
// environments), through APP_ENV and through NODE_ENV.
func TestInvariant_SecretsAndModeMatrix(t *testing.T) {
	modes := []string{"", "development", "test", "production", "staging", "Production", "  production  "}
	secrets := []string{"", "   ", "short", strings.Repeat("x", 31), invGoodSecret, "  " + invGoodSecret + "  ", DevJWTSecret}
	admins := []string{"", " ", "k", "a-real-admin-key", DevAdminAuthKey}
	for _, viaNode := range []bool{false, true} {
		for _, mode := range modes {
			for _, secret := range secrets {
				for _, admin := range admins {
					vars := map[string]string{"JWT_SECRET_KEY": secret, "ADMIN_AUTH_KEY": admin}
					if viaNode {
						vars["NODE_ENV"] = mode
					} else {
						vars["APP_ENV"] = mode
						vars["NODE_ENV"] = "production" // APP_ENV wins when set
						if strings.TrimSpace(mode) == "" {
							delete(vars, "NODE_ENV")
						}
					}
					env, err := ParseEnv(MapEnv(vars))

					m, s, a := strings.TrimSpace(mode), strings.TrimSpace(secret), strings.TrimSpace(admin)
					if m == "" {
						m = "development"
					}
					known := m == "development" || m == "test" || m == "production"
					prod := m == "production"
					ok := known && (s == "" || len(s) >= 32)
					if prod && (s == "" || a == "" || s == DevJWTSecret || a == DevAdminAuthKey) {
						ok = false
					}
					if (err == nil) != ok {
						t.Errorf("mode %q, secret %q, admin %q (NODE_ENV: %v): err %v, want accepted=%v", mode, secret, admin, viaNode, err, ok)
						continue
					}
					if err != nil {
						continue
					}
					wantSecret, wantAdmin := s, a
					if s == "" {
						wantSecret = DevJWTSecret
					}
					if a == "" {
						wantAdmin = DevAdminAuthKey
					}
					if env.Mode != m || env.JWTSecret != wantSecret || env.AdminAuthKey != wantAdmin || len(env.JWTSecret) < 32 ||
						env.IsProduction() != prod || env.IsTest() != (m == "test") || env.IsDevelopment() != (m == "development") {
						t.Errorf("mode %q, secret %q, admin %q: %+v", mode, secret, admin, env)
					}
				}
			}
		}
	}
}

// Invariant: the development secrets themselves satisfy the rules they
// stand in for. EXHAUSTIVE (two constants).
func TestInvariant_DevelopmentSecretsAreWellFormed(t *testing.T) {
	if len(DevJWTSecret) < 32 || DevAdminAuthKey == "" {
		t.Errorf("DevJWTSecret has %d characters, DevAdminAuthKey %q", len(DevJWTSecret), DevAdminAuthKey)
	}
	for _, mode := range []string{"development", "test"} {
		env, err := ParseEnv(MapEnv(map[string]string{"APP_ENV": mode}))
		if err != nil || env.JWTSecret != "dev-only-jwt-secret-change-me-before-you-ship-0000" || env.AdminAuthKey != "dev-only-admin-key" {
			t.Errorf("%s: %+v, %v", mode, env, err)
		}
	}
}

// Invariant: PORT is a whole number 1..65535 or an error, never a
// silent 3000. EXHAUSTIVE over every integer -70..66000 and the listed
// spellings.
func TestInvariant_PortIsAPortOrAnError(t *testing.T) {
	for n := -70; n <= 66000; n++ {
		env, err := ParseEnv(MapEnv(map[string]string{"PORT": strconv.Itoa(n), "TRUSTED_PROXIES": "none"}))
		if ok := n >= 1 && n <= 65535; (err == nil) != ok || (ok && (env.Port != n || env.Origin != "http://localhost:"+strconv.Itoa(n))) {
			t.Fatalf("PORT=%d: port %d, origin %q, %v", n, env.Port, env.Origin, err)
		}
	}
	for value, want := range map[string]int{"": 3000, "  ": 3000, " 8080 ": 8080, "080": 80, "+80": 80,
		"80.0": 0, "8e3": 0, "0x50": 0, "80a": 0, "eighty": 0, "8 0": 0, "99999999999999999999": 0, "-0": 0, "\u0668\u0660": 0} {
		env, err := ParseEnv(MapEnv(map[string]string{"PORT": value}))
		if (err == nil) != (want != 0) || (want != 0 && env.Port != want) {
			t.Errorf("PORT=%q: port %d, %v; want %d", value, env.Port, err, want)
		}
		if err != nil && !strings.Contains(err.Error(), "  PORT: must be a port number") {
			t.Errorf("PORT=%q: %v", value, err)
		}
	}
}

// Invariant: ORIGIN is an http(s) URL with a host or an error; one
// trailing slash is dropped, the passkey domain defaults to its host
// name, and RP_ID overrides it. EXHAUSTIVE over the listed values.
func TestInvariant_OriginAndRPID(t *testing.T) {
	for value, want := range map[string][2]string{
		"":                             {"http://localhost:3000", "localhost"},
		"https://app.example.com":      {"https://app.example.com", "app.example.com"},
		"https://app.example.com/":     {"https://app.example.com", "app.example.com"},
		" https://app.example.com ":    {"https://app.example.com", "app.example.com"},
		"http://localhost:5173":        {"http://localhost:5173", "localhost"},
		"https://APP.example.com:8443": {"https://APP.example.com:8443", "APP.example.com"},
		"http://[::1]:3000":            {"http://[::1]:3000", "::1"},
		"http://127.0.0.1:3000/":       {"http://127.0.0.1:3000", "127.0.0.1"},
	} {
		env, err := ParseEnv(MapEnv(map[string]string{"ORIGIN": value}))
		if err != nil || env.Origin != want[0] || env.RPID != want[1] {
			t.Errorf("ORIGIN=%q: origin %q, RP ID %q, %v; want %q, %q", value, env.Origin, env.RPID, err, want[0], want[1])
		}
	}
	for _, value := range []string{"app.example.com", "localhost:3000", "//app.example.com", "ftp://app.example.com", "ws://app.example.com",
		"http://", "https:///path", "http:app.example.com", "javascript:alert(1)", "/relative", "http://a b", "http://[::1", "https://%zz"} {
		if env, err := ParseEnv(MapEnv(map[string]string{"ORIGIN": value})); err == nil || !strings.Contains(err.Error(), "  ORIGIN: must be an http(s) URL") {
			t.Errorf("ORIGIN=%q accepted as %q: %v", value, env.Origin, err)
		}
	}
	env, err := ParseEnv(MapEnv(map[string]string{"ORIGIN": "https://app.example.com", "RP_ID": "example.com", "RP_NAME": "Acme"}))
	if err != nil || env.RPID != "example.com" || env.RPName != "Acme" {
		t.Errorf("RP_ID override: %+v, %v", env, err)
	}
	cfg := Default(env)
	if cfg.Passkey.RPID != "example.com" || cfg.Passkey.RPName != "Acme" || cfg.Passkey.Origin != "https://app.example.com" {
		t.Errorf("passkey config %+v", cfg.Passkey)
	}
}

// Invariant: TRUSTED_PROXIES is a list of addresses and CIDR ranges or
// an error naming the bad entry; unset means the private networks, and
// "none" means nobody. Every prefix comes out masked. EXHAUSTIVE over
// the listed values.
func TestInvariant_TrustedProxies(t *testing.T) {
	show := func(ps []netip.Prefix) string {
		out := make([]string, len(ps))
		for i, p := range ps {
			out[i] = p.String()
		}
		return strings.Join(out, " ")
	}
	for value, want := range map[string]string{
		"":                        "127.0.0.0/8 ::1/128 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7 169.254.0.0/16 fe80::/10",
		"  ":                      "127.0.0.0/8 ::1/128 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7 169.254.0.0/16 fe80::/10",
		"none":                    "",
		"NONE":                    "",
		" None ":                  "",
		"10.1.2.3":                "10.1.2.3/32",
		"2001:db8::1":             "2001:db8::1/128",
		"10.1.2.3/8":              "10.0.0.0/8",
		"10.0.0.0/8, 192.168.1.9": "10.0.0.0/8 192.168.1.9/32",
		"10.0.0.0/8,,":            "10.0.0.0/8",
		"2001:db8:ffff::/32":      "2001:db8::/32",
		"0.0.0.0/0":               "0.0.0.0/0",
		"::/0":                    "::/0",
	} {
		env, err := ParseEnv(MapEnv(map[string]string{"TRUSTED_PROXIES": value}))
		if err != nil || show(env.TrustedProxies) != want {
			t.Errorf("TRUSTED_PROXIES=%q: %q, %v; want %q", value, show(env.TrustedProxies), err, want)
		}
	}
	for value, bad := range map[string]string{
		"all": `"all"`, "10.0.0.0/33": `"10.0.0.0/33"`, "10.0.0.0/8, nope": `"nope"`, "10.0.0/8": `"10.0.0/8"`, "none, 10.0.0.1": `"none"`,
		"10.0.0.1-10.0.0.9": `"10.0.0.1-10.0.0.9"`, "localhost": `"localhost"`, "10.0.0.0/": `"10.0.0.0/"`, "fe80::1%eth0/64": `"fe80::1%eth0/64"`,
	} {
		_, err := ParseEnv(MapEnv(map[string]string{"TRUSTED_PROXIES": value}))
		if err == nil || !strings.Contains(err.Error(), "  TRUSTED_PROXIES: "+bad+" is not an IP address or CIDR range") {
			t.Errorf("TRUSTED_PROXIES=%q: %v", value, err)
		}
	}
	if len(PrivateNetworks) != 8 {
		t.Errorf("PrivateNetworks has %d entries", len(PrivateNetworks))
	}
}

// Invariant: LOG_LEVEL is one of groot's seven names in any letter case
// or an error, and each mode has its own default level unless LOG_LEVEL
// is set. EXHAUSTIVE over the names x three spellings, the listed
// strangers, and 3 modes.
func TestInvariant_LogLevel(t *testing.T) {
	for _, name := range []string{"trace", "debug", "info", "warn", "error", "fatal", "silent"} {
		for _, spelled := range []string{name, strings.ToUpper(name), "  " + strings.ToUpper(name[:1]) + name[1:] + " "} {
			env, err := ParseEnv(MapEnv(map[string]string{"LOG_LEVEL": spelled}))
			if err != nil || env.LogLevel != name || Default(env).Logging.Level != name {
				t.Errorf("LOG_LEVEL=%q: %q, %v", spelled, env.LogLevel, err)
			}
		}
	}
	for _, bad := range []string{"warning", "verbose", "off", "none", "0", "info,debug", "in fo", "err", "critical"} {
		if _, err := ParseEnv(MapEnv(map[string]string{"LOG_LEVEL": bad})); err == nil ||
			!strings.Contains(err.Error(), "  LOG_LEVEL: must be trace, debug, info, warn, error, fatal or silent") {
			t.Errorf("LOG_LEVEL=%q: %v", bad, err)
		}
	}
	for mode, want := range map[string]string{"development": "debug", "test": "silent", "production": "info"} {
		if got := Default(Env{Mode: mode}).Logging.Level; got != want {
			t.Errorf("%s: default level %q, want %q", mode, got, want)
		}
	}
}

// Invariant: every problem is reported in one error, one line each, and
// no value is silently replaced by a default. EXHAUSTIVE over all 64
// subsets of six bad variables.
func TestInvariant_EveryProblemIsReported(t *testing.T) {
	bad := [][3]string{
		{"APP_ENV", "staging", "  APP_ENV: must be development, test or production"},
		{"PORT", "zero", "  PORT: must be a port number"},
		{"ORIGIN", "example.com", "  ORIGIN: must be an http(s) URL"},
		{"JWT_SECRET_KEY", "short", "  JWT_SECRET_KEY: must be at least 32 characters"},
		{"TRUSTED_PROXIES", "everyone", `  TRUSTED_PROXIES: "everyone" is not an IP address or CIDR range`},
		{"LOG_LEVEL", "loud", "  LOG_LEVEL: must be trace, debug, info, warn, error, fatal or silent"},
	}
	for mask := 0; mask < 1<<len(bad); mask++ {
		vars := map[string]string{}
		var want []string
		for i, b := range bad {
			if mask&(1<<i) != 0 {
				vars[b[0]] = b[1]
				want = append(want, b[2])
			}
		}
		_, err := ParseEnv(MapEnv(vars))
		if mask == 0 {
			if err != nil {
				t.Errorf("no bad variable: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%v accepted", vars)
			continue
		}
		lines := strings.Split(err.Error(), "\n")
		if lines[0] != "invalid environment variables:" || len(lines) != len(want)+1 {
			t.Errorf("%v: %q", vars, err.Error())
			continue
		}
		for _, w := range want {
			if !strings.Contains(err.Error()+"\n", w+"\n") {
				t.Errorf("%v: %q lacks %q", vars, err.Error(), w)
			}
		}
	}
}

// Invariant: the defaults are the same in every mode except where the
// mode is the point (jobs in tests, the log level), and Load applies the
// override after them and returns no Config on a bad environment.
// EXHAUSTIVE over the three modes.
func TestInvariant_DefaultsAndLoad(t *testing.T) {
	for _, mode := range []string{"development", "test", "production"} {
		c := Default(Env{Mode: mode, Origin: "https://x.test", RPID: "x.test", RPName: "X", SentryDSN: "dsn", SentryRelease: "r1"})
		if c.App.Name != "Groot" || c.Auth.SessionTTL != 720*time.Hour || c.Auth.PasswordIterations != 100000 ||
			c.Jobs.Enabled != (mode != "test") || c.Jobs.PollInterval != 5*time.Second || c.Jobs.BatchSize != 10 || c.Jobs.RetryLimit != 3 ||
			c.Jobs.RetryDelay != time.Minute || c.Jobs.ActiveTimeout != 5*time.Minute || c.Jobs.KeepCompletedDays != 7 || !c.Jobs.RunInline ||
			c.Passkey.Origin != "https://x.test" || c.Passkey.RPID != "x.test" || c.Passkey.RPName != "X" ||
			c.RateLimits.Auth != (RateLimitWindow{15 * time.Minute, 20}) || c.RateLimits.Admin != (RateLimitWindow{15 * time.Minute, 20}) ||
			c.RateLimits.Storage != (RateLimitWindow{15 * time.Minute, 100}) || c.RateLimits.Upload != (RateLimitWindow{15 * time.Minute, 50}) ||
			c.RateLimits.OAuth != (RateLimitWindow{15 * time.Minute, 60}) || c.MCP.Path != "/mcp" || !c.MCP.DynamicClientRegistration ||
			c.MCP.AccessTokenTTL != time.Hour || c.MCP.RefreshTokenTTL != 720*time.Hour || c.Storage.MaxUploadBytes != 104857600 ||
			c.Sentry.DSN != "dsn" || c.Sentry.Release != "r1" {
			t.Errorf("%s: %+v", mode, c)
		}
	}
	env, cfg, err := Load(MapEnv(map[string]string{"APP_ENV": "test"}), func(env Env, c *Config) {
		if c.App.Name != "Groot" || !env.IsTest() {
			t.Errorf("the override ran before the defaults: %+v", c.App)
		}
		c.App.Name = "Mine"
	})
	if err != nil || cfg.App.Name != "Mine" || cfg.Jobs.BatchSize != 10 || env.Mode != "test" {
		t.Errorf("Load: %+v %+v %v", env, cfg.App, err)
	}
	if _, cfg, err := Load(MapEnv(map[string]string{"PORT": "x"}), func(Env, *Config) { t.Error("the override ran on a bad environment") }); err == nil || !reflect.DeepEqual(cfg, Config{}) {
		t.Errorf("Load on a bad environment: %+v, %v", cfg, err)
	}
	if _, cfg, err := Load(MapEnv(nil), nil); err != nil || cfg.App.Name != "Groot" {
		t.Errorf("Load with no override: %v", err)
	}
}

// Invariant: DATABASE_URL, UPLOADS_DIR and the CORS list have one
// reading each. EXHAUSTIVE over the listed values.
func TestInvariant_PathsAndCORSList(t *testing.T) {
	for _, c := range []struct {
		vars            map[string]string
		db, dbPath, ups string
	}{
		{map[string]string{}, "data/dev.db", "data/dev.db", "local/uploads"},
		{map[string]string{"APP_ENV": "test"}, "data/dev.db", "data/dev.db", "local/uploads"},
		{map[string]string{"APP_ENV": "production", "JWT_SECRET_KEY": invGoodSecret, "ADMIN_AUTH_KEY": "k"}, "/data/prod.db", "/data/prod.db", "/data/uploads"},
		{map[string]string{"APP_ENV": "production", "JWT_SECRET_KEY": invGoodSecret, "ADMIN_AUTH_KEY": "k", "DATABASE_URL": "file:/srv/app/x.db"}, "file:/srv/app/x.db", "/srv/app/x.db", "/srv/app/uploads"},
		{map[string]string{"DATABASE_URL": "file:./x.db", "UPLOADS_DIR": " /tmp/up "}, "file:./x.db", "./x.db", "/tmp/up"},
	} {
		env, err := ParseEnv(MapEnv(c.vars))
		if err != nil || env.DatabaseURL != c.db || env.DatabasePath() != c.dbPath || env.UploadsDir != c.ups {
			t.Errorf("%v: %q %q %q, %v", c.vars, env.DatabaseURL, env.DatabasePath(), env.UploadsDir, err)
		}
	}
	for value, want := range map[string][]string{
		"":                                      nil,
		" , ,":                                  nil,
		"https://a.test":                        {"https://a.test"},
		"https://a.test/, http://b.test:8080 ,": {"https://a.test", "http://b.test:8080"},
		"https://a.test,https://a.test":         {"https://a.test", "https://a.test"},
	} {
		env, err := ParseEnv(MapEnv(map[string]string{"CORS_ALLOWED_ORIGINS": value}))
		if err != nil || !reflect.DeepEqual(env.CORSOrigins, want) {
			t.Errorf("CORS_ALLOWED_ORIGINS=%q: %q, %v", value, env.CORSOrigins, err)
		}
	}
}

// FuzzParseEnv: parsing never panics on any values, an accepted
// environment satisfies every rule, and a refused one says why.
// PROPERTY (fuzzing).
func FuzzParseEnv(f *testing.F) {
	f.Add("", "", "", "", "", "", "")
	f.Add("production", "8080", "https://app.example.com/", invGoodSecret, "10.0.0.0/8,::1", "WARN", "https://a.test, https://b.test/")
	f.Add("staging", "0", "ftp://x", "short", "nope/99", "loud", ",,,")
	f.Add("test", "65536", "http://[::1]:1/", DevJWTSecret, "none", "silent", "\x00")
	f.Add("development", "-1", "http://%41/", strings.Repeat("\u00e9", 16), "1.2.3.4/0", "", " ")
	f.Fuzz(func(t *testing.T, mode, port, origin, secret, proxies, level, cors string) {
		env, err := ParseEnv(MapEnv(map[string]string{"APP_ENV": mode, "PORT": port, "ORIGIN": origin, "JWT_SECRET_KEY": secret,
			"ADMIN_AUTH_KEY": "an-admin-key", "TRUSTED_PROXIES": proxies, "LOG_LEVEL": level, "CORS_ALLOWED_ORIGINS": cors}))
		if err != nil {
			lines := strings.Split(err.Error(), "\n")
			if lines[0] != "invalid environment variables:" || len(lines) < 2 {
				t.Fatalf("error %q", err.Error())
			}
			return
		}
		if env.Mode != "development" && env.Mode != "test" && env.Mode != "production" {
			t.Fatalf("mode %q accepted", env.Mode)
		}
		if env.Port < 1 || env.Port > 65535 {
			t.Fatalf("port %d accepted", env.Port)
		}
		u, perr := url.Parse(env.Origin)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			t.Fatalf("origin %q accepted", env.Origin)
		}
		if len(env.JWTSecret) < 32 || (env.IsProduction() && env.JWTSecret == DevJWTSecret) {
			t.Fatalf("secret %q accepted in %s", env.JWTSecret, env.Mode)
		}
		for _, p := range env.TrustedProxies {
			if !p.IsValid() || p.Masked() != p {
				t.Fatalf("trusted proxy %v", p)
			}
		}
		switch env.LogLevel {
		case "", "trace", "debug", "info", "warn", "error", "fatal", "silent":
		default:
			t.Fatalf("log level %q accepted", env.LogLevel)
		}
		for _, o := range env.CORSOrigins {
			if o == "" || strings.TrimSpace(o) != o {
				t.Fatalf("CORS origin %q", o)
			}
		}
		if c := Default(env); c.Logging.Level == "" || c.Passkey.Origin != env.Origin {
			t.Fatalf("defaults %+v", c.Logging)
		}
	})
}
