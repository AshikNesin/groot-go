package auth

// Implicit invariants of package auth, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY samples generated inputs with a fixed seed (evidence), and a
// TestFixed_ test is an invariant that did not hold when the test was
// written: the code is fixed and the test stays.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ashiknesin/groot-go/groot/core/api"
	"github.com/ashiknesin/groot-go/groot/core/config"
	"github.com/ashiknesin/groot-go/groot/core/schema"
	"github.com/ashiknesin/groot-go/groot/core/sqlitedb"
)

const invSecret = "0123456789abcdef0123456789abcdef"

// invApp is the service over a real SQLite file, with its routes and a
// clock the test moves.
type invApp struct {
	svc *Service
	db  *sql.DB
	mux *http.ServeMux
	now time.Time
}

func newInvApp(t *testing.T, mode, adminKey string) *invApp {
	t.Helper()
	db, err := sqlitedb.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := schema.Migrate(db); err != nil {
		t.Fatal(err)
	}
	a := &invApp{db: db, now: time.Unix(1_700_000_000, 0)}
	env := config.Env{Mode: mode, JWTSecret: invSecret, AdminAuthKey: adminKey}
	cfg := config.Default(env)
	cfg.Auth.PasswordIterations = 2
	a.svc = New(db, env, &cfg, nil, func() time.Time { return a.now })
	a.mux = http.NewServeMux()
	a.svc.Register(api.NewRouter(a.mux).Group("/api/v1"))
	return a
}

type invReply struct {
	status  int
	code    string
	message string
	data    json.RawMessage
	cookies []*http.Cookie
}

func (a *invApp) call(method, path, body string, hdr map[string]string) invReply {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	var env struct {
		Data  json.RawMessage
		Error struct{ Code, Message string }
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return invReply{rec.Code, env.Error.Code, env.Error.Message, env.Data, rec.Result().Cookies()}
}

func (a *invApp) token(t *testing.T, r invReply) string {
	t.Helper()
	var s SignInResponse
	if err := json.Unmarshal(r.data, &s); err != nil || s.Token == "" {
		t.Fatalf("no token in %d %s %s: %v", r.status, r.code, r.data, err)
	}
	return s.Token
}

func invBearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func invForge(header, payload, secret string) string {
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString([]byte(header)) + "." + enc.EncodeToString([]byte(payload))
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(signing))
	return signing + "." + enc.EncodeToString(m.Sum(nil))
}

// Invariant: VerifyToken(SignToken(c)) is c for every claim set with a
// user id, before its expiry. PROPERTY over seeded random claims.
func TestInvariant_TokenRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 12))
	runes := []rune("aZ09@.+-_ \"\\\u00e9\u4e16\U0001F600<>&")
	for i := 0; i < 3000; i++ {
		email := make([]rune, rng.IntN(20))
		for j := range email {
			email[j] = runes[rng.IntN(len(runes))]
		}
		id := rng.Int64()
		if id == 0 || rng.IntN(4) == 0 {
			id = -1 - rng.Int64N(1000)
		}
		iat := rng.Int64N(1 << 40)
		c := Claims{UserID: id, Email: string(email), TokenVersion: rng.Int64() - rng.Int64(), IssuedAt: iat, ExpiresAt: iat + 1 + rng.Int64N(1<<30)}
		secret := strconv.FormatUint(rng.Uint64(), 36)
		tok, err := SignToken(c, secret)
		if err != nil {
			t.Fatal(err)
		}
		got, err := VerifyToken(tok, secret, time.Unix(c.ExpiresAt-1, 999_999_999))
		if err != nil || got != c {
			t.Fatalf("round trip of %+v: %+v, %v", c, got, err)
		}
		if _, err := VerifyToken(tok, secret+"x", time.Unix(c.IssuedAt, 0)); err != ErrBadToken {
			t.Fatalf("a longer secret verified %+v", c)
		}
	}
}

// Invariant: a token differing from a valid one in any single bit, any
// single character, or by losing or gaining characters at the end, is
// refused. EXHAUSTIVE for one token: every bit flip, every substitution
// from the base64url alphabet plus "." and "=", every prefix, and every
// one-character extension.
func TestInvariant_AnyTamperIsRefused(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	tok, err := SignToken(Claims{UserID: 7, Email: "a@b.co", TokenVersion: 3, IssuedAt: now.Unix(), ExpiresAt: now.Unix() + 60}, invSecret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyToken(tok, invSecret, now); err != nil {
		t.Fatal(err)
	}
	refused := func(kind, forged string) {
		if forged == tok {
			return
		}
		if c, err := VerifyToken(forged, invSecret, now); err != ErrBadToken {
			t.Fatalf("%s accepted as %+v, %v:\n%s\n%s", kind, c, err, forged, tok)
		}
	}
	for i := 0; i < len(tok); i++ {
		for bit := 0; bit < 8; bit++ {
			b := []byte(tok)
			b[i] ^= 1 << bit
			refused("bit flip", string(b))
		}
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.=+/"
	for i := 0; i < len(tok); i++ {
		for j := 0; j < len(alphabet); j++ {
			refused("substitution", tok[:i]+string(alphabet[j])+tok[i+1:])
		}
	}
	for i := 0; i < len(tok); i++ {
		refused("prefix", tok[:i])
		refused("suffix", tok[i+1:])
	}
	for j := 0; j < len(alphabet); j++ {
		refused("extension", tok+string(alphabet[j]))
		refused("extension", string(alphabet[j])+tok)
	}
	parts := strings.Split(tok, ".")
	for _, forged := range []string{
		parts[0] + "." + parts[1] + ".", parts[0] + "." + parts[1], parts[0] + ".." + parts[2], "." + parts[1] + "." + parts[2],
		parts[1] + "." + parts[0] + "." + parts[2], tok + "." + parts[2], tok + "=", " " + tok, tok + "\n", "", "..", "a.b.c",
	} {
		refused("reshaped", forged)
	}
}

// Invariant: only alg "HS256" verifies. A token whose header names any
// other algorithm is refused even when its signature is a correct
// HMAC-SHA256 under the server's secret, and an HS256 token verifies
// whatever else its header holds. EXHAUSTIVE over the listed headers.
func TestInvariant_AlgorithmConfusionIsRefused(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	payload := `{"userId":1,"email":"a@b.co","tokenVersion":0,"iat":1700000000,"exp":1700000060}`
	for _, header := range []string{
		`{"alg":"none","typ":"JWT"}`, `{"alg":"None"}`, `{"alg":"NONE"}`, `{"alg":"nOnE"}`, `{"alg":""}`, `{"typ":"JWT"}`, `{}`,
		`{"alg":"hs256"}`, `{"alg":"HS256 "}`, `{"alg":"HS384"}`, `{"alg":"HS512"}`, `{"alg":"RS256"}`, `{"alg":"ES256"}`, `{"alg":"PS256"}`,
		`{"alg":null}`, `{"alg":256}`, `{"alg":["HS256"]}`, `["HS256"]`, `"HS256"`, `null`, `not json`, ``,
	} {
		signed := invForge(header, payload, invSecret)
		unsigned := signed[:strings.LastIndex(signed, ".")+1]
		for _, tok := range []string{signed, unsigned, invForge(header, payload, "")} {
			if c, err := VerifyToken(tok, invSecret, now); err != ErrBadToken {
				t.Errorf("header %s accepted as %+v, %v", header, c, err)
			}
		}
	}
	for _, header := range []string{`{"alg":"HS256"}`, `{"typ":"JWT","alg":"HS256"}`, `{"alg":"HS256","kid":"1","crit":["x"]}`} {
		if c, err := VerifyToken(invForge(header, payload, invSecret), invSecret, now); err != nil || c.UserID != 1 {
			t.Errorf("header %s refused: %+v, %v", header, c, err)
		}
	}
}

// Invariant: a token is valid strictly before its exp second and dead
// from it on; a correctly signed token with no exp, no user id or broken
// claims never verifies. EXHAUSTIVE over the boundary instants and the
// listed payloads.
func TestInvariant_ExpiryBoundaryAndClaims(t *testing.T) {
	const exp = 1_700_000_060
	tok, _ := SignToken(Claims{UserID: 1, Email: "a@b.co", IssuedAt: exp - 60, ExpiresAt: exp}, invSecret)
	for _, c := range []struct {
		at   time.Time
		want bool
	}{
		{time.Unix(0, 0), true},
		{time.Unix(exp-60, 0), true},
		{time.Unix(exp-1, 0), true},
		{time.Unix(exp-1, 999_999_999), true},
		{time.Unix(exp, 0), false},
		{time.Unix(exp, 1), false},
		{time.Unix(exp+1, 0), false},
		{time.Unix(1<<40, 0), false},
	} {
		_, err := VerifyToken(tok, invSecret, c.at)
		if (err == nil) != c.want {
			t.Errorf("at %d.%09d: err %v, want valid=%v", c.at.Unix(), c.at.Nanosecond(), err, c.want)
		}
	}
	now := time.Unix(exp-1, 0)
	for _, payload := range []string{
		`{"userId":1,"email":"a@b.co"}`,
		`{"userId":1,"exp":0}`,
		`{"userId":1,"exp":-5}`,
		`{"userId":0,"exp":1700000060}`,
		`{"exp":1700000060}`,
		`{"userId":"1","exp":1700000060}`,
		`{"userId":1,"exp":"1700000060"}`,
		`{"userId":1.5,"exp":1700000060}`,
		`{"userId":1,"exp":1700000060.5}`,
		`[1,1700000060]`, `null`, `1`, ``, `{"userId":1,"exp":1700000060`,
	} {
		if c, err := VerifyToken(invForge(`{"alg":"HS256","typ":"JWT"}`, payload, invSecret), invSecret, now); err != ErrBadToken {
			t.Errorf("payload %s accepted as %+v, %v", payload, c, err)
		}
	}
}

// FuzzVerifyToken: VerifyToken never panics on any token text, and only
// accepts a token that it would itself have signed. PROPERTY (fuzzing).
func FuzzVerifyToken(f *testing.F) {
	good, _ := SignToken(Claims{UserID: 1, Email: "a@b.co", ExpiresAt: 2_000_000_000}, invSecret)
	for _, s := range []string{good, "", ".", "..", "a.b.c", good + ".", good[:len(good)-1], strings.ReplaceAll(good, ".", ".."), "\x00.\xff.\x80"} {
		f.Add(s, invSecret)
	}
	f.Fuzz(func(t *testing.T, token, secret string) {
		c, err := VerifyToken(token, secret, time.Unix(1_700_000_000, 0))
		if err != nil {
			if err != ErrBadToken || c != (Claims{}) {
				t.Fatalf("VerifyToken(%q) = %+v, %v", token, c, err)
			}
			return
		}
		parts := strings.Split(token, ".")
		m := hmac.New(sha256.New, []byte(secret))
		m.Write([]byte(parts[0] + "." + parts[1]))
		if len(parts) != 3 || parts[2] != base64.RawURLEncoding.EncodeToString(m.Sum(nil)) || c.UserID == 0 || c.ExpiresAt <= 1_700_000_000 {
			t.Fatalf("VerifyToken accepted %q as %+v", token, c)
		}
	})
}

// Invariant: VerifyPassword(p, HashPassword(p)) holds for every password
// and iteration count of at least 1, no other password verifies, and two
// hashes of one password differ. PROPERTY over seeded random passwords.
func TestInvariant_PasswordHashVerifies(t *testing.T) {
	rng := rand.New(rand.NewPCG(13, 14))
	format := regexp.MustCompile(`^pbkdf2-sha256\$[1-9][0-9]*\$[A-Za-z0-9_-]{22}\$[A-Za-z0-9_-]{43}$`)
	runes := []rune("aB1 $\x00\n\u00e9\u4e16\U0001F600")
	for i := 0; i < 400; i++ {
		p := make([]rune, rng.IntN(40))
		for j := range p {
			p[j] = runes[rng.IntN(len(runes))]
		}
		password := string(p)
		if i == 0 {
			password = strings.Repeat("long", 5000)
		}
		iterations := 1 + rng.IntN(3)
		h1, err1 := HashPassword(password, iterations)
		h2, err2 := HashPassword(password, iterations)
		if err1 != nil || err2 != nil || h1 == h2 || !format.MatchString(h1) {
			t.Fatalf("HashPassword(%q, %d) = %q, %q, %v, %v", password, iterations, h1, h2, err1, err2)
		}
		if !VerifyPassword(password, h1) || !VerifyPassword(password, h2) {
			t.Fatalf("hash of %q does not verify: %s", password, h1)
		}
		for _, other := range []string{password + "x", "x" + password, strings.ToUpper(password) + "!", password[:len(password)/2] + "\u0301"} {
			if other != password && VerifyPassword(other, h1) {
				t.Fatalf("%q verified against the hash of %q", other, password)
			}
		}
	}
}

// Fixed; this did not hold: HashPassword accepts an iteration count of 0 (or less)
// and returns, without an error, a hash VerifyPassword always refuses. A
// Config whose Auth.PasswordIterations was never set (a Config built
// without config.Default) creates accounts nobody can sign in to.
func TestFixed_HashZeroIterations(t *testing.T) {
	for _, iterations := range []int{0, -1} {
		h, err := HashPassword("correct horse", iterations)
		if err != nil {
			continue // refusing the count is the fix
		}
		if !VerifyPassword("correct horse", h) {
			t.Errorf("HashPassword(_, %d) = %q, nil: VerifyPassword refuses it", iterations, h)
		}
	}
}

// Invariant: a stored hash that is not groot's format is a failed match,
// never a panic and never a match. EXHAUSTIVE over the listed shapes.
func TestInvariant_MalformedHashNeverVerifies(t *testing.T) {
	good, _ := HashPassword("pw", 1)
	parts := strings.Split(good, "$")
	for _, stored := range []string{
		"", "pw", "$$$", "pbkdf2-sha256", "pbkdf2-sha256$1$" + parts[2], good + "$", "$" + good,
		"pbkdf2-sha1$1$" + parts[2] + "$" + parts[3],
		"PBKDF2-SHA256$1$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$0$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$-1$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$2$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$1.0$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$10000001$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$99999999999999999999$" + parts[2] + "$" + parts[3],
		"pbkdf2-sha256$1$" + parts[2] + "$",
		"pbkdf2-sha256$1$" + parts[2] + "$!!!",
		"pbkdf2-sha256$1$!!!$" + parts[3],
		"pbkdf2-sha256$1$" + parts[2] + "$" + parts[3] + "AA",
		"pbkdf2-sha256$1$" + parts[2] + "A$" + parts[3],
	} {
		if VerifyPassword("pw", stored) {
			t.Errorf("%q verified", stored)
		}
	}
	if !VerifyPassword("pw", good) {
		t.Fatal("the control hash does not verify")
	}
}

// Fixed; this did not hold: the format fixes the hash at 32 bytes, yet a stored
// hash cut short still verifies, because the derived key is cut to the
// stored length before the compare. With one byte left, one password in
// 256 matches. (It takes write access to the users table to store one.)
func TestFixed_TruncatedHashVerifies(t *testing.T) {
	good, _ := HashPassword("pw", 1)
	parts := strings.Split(good, "$")
	for _, keep := range []int{42, 22, 2} { // 31, 16 and 1 bytes of the 32
		stored := strings.Join(parts[:3], "$") + "$" + parts[3][:keep]
		if VerifyPassword("pw", stored) {
			t.Errorf("a hash cut to %d of its 43 characters verifies: %s", keep, stored)
		}
	}
}

// FuzzVerifyPassword: VerifyPassword never panics on any stored text.
// PROPERTY (fuzzing; stored hashes asking for over 2000 rounds are skipped
// to keep each run fast).
func FuzzVerifyPassword(f *testing.F) {
	good, _ := HashPassword("pw", 1)
	for _, s := range []string{good, "", "$$$", "pbkdf2-sha256$1$$", "pbkdf2-sha256$1$AA$AA", "pbkdf2-sha256$+1$AA$AA", "pbkdf2-sha256$1$A$A"} {
		f.Add("pw", s)
	}
	f.Fuzz(func(t *testing.T, password, stored string) {
		if parts := strings.Split(stored, "$"); len(parts) == 4 {
			if n, _ := strconv.Atoi(parts[1]); n > 2000 || len(parts[3]) > 4096 {
				t.Skip()
			}
		}
		if VerifyPassword(password, stored) && !strings.HasPrefix(stored, "pbkdf2-sha256$") {
			t.Fatalf("%q verified against %q", password, stored)
		}
	})
}

// Invariant: a login for an unknown email spends a real password check:
// the stand-in hash is well formed, matches nothing, and runs as many
// rounds as the default configuration hashes new passwords with, so the
// two paths take the same time. EXHAUSTIVE (one constant).
func TestInvariant_DummyHashCostsARealCheck(t *testing.T) {
	parts := strings.Split(dummyHash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" || parts[1] != "100000" {
		t.Fatalf("dummy hash %q", dummyHash)
	}
	salt, err1 := base64.RawURLEncoding.DecodeString(parts[2])
	key, err2 := base64.RawURLEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(salt) != 16 || len(key) != 32 {
		t.Fatalf("dummy hash salt %d bytes (%v), key %d bytes (%v)", len(salt), err1, len(key), err2)
	}
	if got := config.Default(config.Env{Mode: "production"}).Auth.PasswordIterations; got != 100000 {
		t.Errorf("default PasswordIterations = %d, the dummy hash runs 100000", got)
	}
	if VerifyPassword("", dummyHash) || VerifyPassword("password", dummyHash) {
		t.Error("a password matches the dummy hash")
	}
}

// Invariant: logging out ends every session minted before it for that
// account and no other account's; a session also dies with its account.
// The lookup is the prepared statement, run here through 12 sign-in and
// sign-out cycles. EXHAUSTIVE over the token states of two accounts.
func TestInvariant_RevocationStopsEverySessionOfTheAccount(t *testing.T) {
	a := newInvApp(t, "test", "admin-key")
	if r := a.call("POST", "/api/v1/auth/setup", `{"email":"one@example.com","password":"secret1"}`, nil); r.status != 201 {
		t.Fatalf("setup: %+v", r)
	}
	if r := a.call("POST", "/api/v1/auth/users", `{"email":"two@example.com","password":"secret2"}`, map[string]string{"X-Admin-Auth-Key": "admin-key"}); r.status != 201 {
		t.Fatalf("create: %+v", r)
	}
	login := func(email, password string) string {
		r := a.call("POST", "/api/v1/auth/login", `{"email":"`+email+`","password":"`+password+`"}`, nil)
		if r.status != 200 {
			t.Fatalf("login %s: %+v", email, r)
		}
		return a.token(t, r)
	}
	me := func(token string) invReply { return a.call("GET", "/api/v1/auth/me", "", invBearer(token)) }
	other := login("two@example.com", "secret2")
	var dead []string
	for cycle := 0; cycle < 12; cycle++ {
		a.now = a.now.Add(time.Second)
		first, second := login("one@example.com", "secret1"), login("one@example.com", "secret1")
		for _, tok := range []string{first, second, other} {
			if r := me(tok); r.status != 200 {
				t.Fatalf("cycle %d: a live session answered %+v", cycle, r)
			}
		}
		if r := a.call("POST", "/api/v1/auth/logout", "", invBearer(first)); r.status != 200 {
			t.Fatalf("cycle %d: logout %+v", cycle, r)
		}
		dead = append(dead, first, second)
		for _, tok := range dead {
			if r := me(tok); r.status != 401 || r.code != "SESSION_INVALID" || r.message != "Session ended: sign in again" {
				t.Fatalf("cycle %d: an ended session answered %+v", cycle, r)
			}
			if r := a.call("POST", "/api/v1/auth/logout", "", invBearer(tok)); r.status != 401 {
				t.Fatalf("cycle %d: an ended session logged out: %+v", cycle, r)
			}
		}
		if r := me(other); r.status != 200 {
			t.Fatalf("cycle %d: another account's session ended: %+v", cycle, r)
		}
	}
	if _, err := a.db.Exec(`DELETE FROM users WHERE email = 'two@example.com'`); err != nil {
		t.Fatal(err)
	}
	if r := me(other); r.status != 401 || r.code != "SESSION_INVALID" || r.message != "Account no longer exists" {
		t.Errorf("a deleted account's session answered %+v", r)
	}
}

// Invariant: a session token lives exactly SessionTTL (30 days): it
// works one second before that and is refused from that second on.
// EXHAUSTIVE over the boundary instants.
func TestInvariant_SessionLifetimeBoundary(t *testing.T) {
	a := newInvApp(t, "test", "admin-key")
	start := a.now
	r := a.call("POST", "/api/v1/auth/setup", `{"email":"one@example.com","password":"secret1"}`, nil)
	tok := a.token(t, r)
	for _, c := range []struct {
		after  time.Duration
		status int
	}{{0, 200}, {2_591_999 * time.Second, 200}, {2_592_000 * time.Second, 401}, {2_592_001 * time.Second, 401}} {
		a.now = start.Add(c.after)
		if r := a.call("GET", "/api/v1/auth/me", "", invBearer(tok)); r.status != c.status {
			t.Errorf("after %v: %+v, want %d", c.after, r, c.status)
		}
	}
	if len(r.cookies) != 1 || r.cookies[0].MaxAge != 2_592_000 {
		t.Errorf("cookies %+v", r.cookies)
	}
}

// Invariant: the session cookie is always httpOnly on path /, Secure and
// SameSite=Strict exactly in production (Lax otherwise), and logout
// expires it with the same attributes. EXHAUSTIVE over the three modes.
func TestInvariant_CookieAttributesByMode(t *testing.T) {
	for mode, want := range map[string]struct {
		secure bool
		same   http.SameSite
	}{"production": {true, http.SameSiteStrictMode}, "development": {false, http.SameSiteLaxMode}, "test": {false, http.SameSiteLaxMode}} {
		a := newInvApp(t, mode, "admin-key")
		r := a.call("POST", "/api/v1/auth/setup", `{"email":"one@example.com","password":"secret1"}`, nil)
		out := a.call("POST", "/api/v1/auth/logout", "", invBearer(a.token(t, r)))
		for name, cookies := range map[string][]*http.Cookie{"sign-in": r.cookies, "logout": out.cookies} {
			if len(cookies) != 1 {
				t.Fatalf("%s %s: cookies %+v", mode, name, cookies)
			}
			c := cookies[0]
			if c.Name != "token" || c.Path != "/" || !c.HttpOnly || c.Secure != want.secure || c.SameSite != want.same || c.Domain != "" {
				t.Errorf("%s %s: cookie %+v", mode, name, c)
			}
			if name == "logout" && (c.Value != "" || c.MaxAge >= 0) {
				t.Errorf("%s logout: cookie not expired: %+v", mode, c)
			}
		}
	}
}

// Invariant: the session token is the cookie when it has a value, else
// the Bearer header, else nothing; only the exact "Bearer " prefix
// counts. EXHAUSTIVE over the listed header combinations.
func TestInvariant_ReadTokenPrecedence(t *testing.T) {
	for _, c := range []struct {
		cookie, authorization, want string
	}{
		{"", "", ""},
		{"token=c", "", "c"},
		{"", "Bearer b", "b"},
		{"token=c", "Bearer b", "c"},
		{"token=", "Bearer b", "b"},
		{"other=x", "Bearer b", "b"},
		{"other=x; token=c", "", "c"},
		{"", "bearer b", ""},
		{"", "Bearer", ""},
		{"", "Bearer ", ""},
		{"", "Basic b", ""},
		{"", "Bearer  b", " b"},
		{"", "Token Bearer b", ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if c.cookie != "" {
			r.Header.Set("Cookie", c.cookie)
		}
		if c.authorization != "" {
			r.Header.Set("Authorization", c.authorization)
		}
		if got := ReadToken(r); got != c.want {
			t.Errorf("cookie %q, Authorization %q: %q, want %q", c.cookie, c.authorization, got, c.want)
		}
	}
}

// Invariant: the admin routes open only for the exact configured key: no
// header is 401, anything else 403; and when no key is configured, no
// header value opens them. EXHAUSTIVE over the listed header values for
// a set and an unset key.
func TestInvariant_AdminKeyIsExact(t *testing.T) {
	a := newInvApp(t, "test", "admin-key")
	for header, want := range map[string]int{
		"": 401, "admin-key": 200, "admin-ke": 403, "admin-key ": 403, "admin-keyx": 403,
		"Admin-Key": 403, "admin-key\x00": 403, "x": 403, "admin-key,admin-key": 403,
	} {
		hdr := map[string]string{}
		if header != "" {
			hdr["X-Admin-Auth-Key"] = header
		}
		if r := a.call("GET", "/api/v1/auth/users", "", hdr); r.status != want {
			t.Errorf("key %q: %+v, want %d", header, r, want)
		}
	}
	unset := newInvApp(t, "test", "")
	for header, want := range map[string]int{"": 401, "x": 403, "admin-key": 403, "\x00": 403, "null": 403, "undefined": 403} {
		hdr := map[string]string{}
		if header != "" {
			hdr["X-Admin-Auth-Key"] = header
		}
		if r := unset.call("GET", "/api/v1/auth/users", "", hdr); r.status != want {
			t.Errorf("no key configured, header %q: %+v, want %d", header, r, want)
		}
	}
}

// Invariant: an email is one account whatever its letter case or
// surrounding spaces: it is stored lower-case, signs in under any case,
// and cannot be registered twice. EXHAUSTIVE over the listed spellings.
func TestInvariant_EmailIsCaseInsensitive(t *testing.T) {
	a := newInvApp(t, "test", "admin-key")
	r := a.call("POST", "/api/v1/auth/setup", `{"email":"  MiXed@Example.COM ","password":"secret1"}`, nil)
	var s SignInResponse
	_ = json.Unmarshal(r.data, &s)
	if r.status != 201 || s.User.Email != "mixed@example.com" {
		t.Fatalf("setup: %+v %+v", r, s)
	}
	for _, email := range []string{"mixed@example.com", "MIXED@EXAMPLE.COM", "Mixed@example.Com", " mixed@example.com\t"} {
		body, _ := json.Marshal(map[string]string{"email": email, "password": "secret1"})
		if r := a.call("POST", "/api/v1/auth/login", string(body), nil); r.status != 200 {
			t.Errorf("login as %q: %+v", email, r)
		}
		if r := a.call("POST", "/api/v1/auth/users", string(body), map[string]string{"X-Admin-Auth-Key": "admin-key"}); r.status != 409 || r.code != "CONFLICT" || r.message != "User with this email already exists" {
			t.Errorf("second account as %q: %+v", email, r)
		}
	}
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d accounts, %v", n, err)
	}
}

// FuzzValidEmail: the email check never panics, and what it accepts has
// a local part, an "@" and a dot after it, with no surrounding space.
// PROPERTY (fuzzing).
func FuzzValidEmail(f *testing.F) {
	for _, s := range []string{"a@b.co", "", "@", "a@", "@b.co", "a@b", `"a@b"@c.d`, "A <a@b.co>", "a@b.co ", "a@b..co", "a@[1.2.3.4]", "\xff@b.co", "a@b.co\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		in := CreateUserInput{Email: s, Password: "secret1"}
		err := in.Validate()
		login := LoginInput{Email: s, Password: "x"}
		if (err == nil) != (login.Validate() == nil) {
			t.Fatalf("%q: create %v, login %v", s, err, login.Validate())
		}
		if err != nil {
			return
		}
		e := in.Email
		at := strings.IndexByte(e, '@')
		if at < 1 || !strings.Contains(e[at:], ".") || strings.TrimSpace(e) != e || !utf8.ValidString(e) || strings.ContainsAny(e, "\r\n<>") {
			t.Fatalf("%q accepted as the email %q", s, e)
		}
	})
}

// Invariant: of any number of first-run requests racing each other,
// exactly one creates the admin and every other is told setup is closed
// (403), never a 5xx. PROPERTY (24 concurrent requests, three rounds).
func TestInvariant_OnlyOneFirstUser(t *testing.T) {
	for round := 0; round < 3; round++ {
		a := newInvApp(t, "test", "admin-key")
		const n = 24
		statuses := make([]int, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := a.svc.SetupFirstUser(context.Background(), CreateUserInput{Email: fmt.Sprintf("u%d@example.com", i), Password: "secret1"})
				statuses[i] = 201
				if err != nil {
					statuses[i] = api.AsError(err).Status
				}
			}()
		}
		wg.Wait()
		created, closed := 0, 0
		for _, s := range statuses {
			switch s {
			case 201:
				created++
			case 403:
				closed++
			}
		}
		var users, admins int
		if err := a.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(is_admin), 0) FROM users`).Scan(&users, &admins); err != nil {
			t.Fatal(err)
		}
		if created != 1 || closed != n-1 || users != 1 || admins != 1 {
			t.Fatalf("round %d: %d created, %d closed, statuses %v; %d users, %d admins", round, created, closed, statuses, users, admins)
		}
	}
}

// Invariant: RequireAdmin passes only a signed-in admin: no user on the
// context is 401 SESSION_INVALID, a non-admin 403. EXHAUSTIVE over the
// three states.
func TestInvariant_RequireAdmin(t *testing.T) {
	reached := false
	h := api.Handle(RequireAdmin(func(w http.ResponseWriter, r *http.Request) error { reached = true; return api.NoContent(w) }))
	for _, c := range []struct {
		user   *User
		status int
		pass   bool
	}{{nil, 401, false}, {&User{ID: 1}, 403, false}, {&User{ID: 1, IsAdmin: true}, 204, true}} {
		reached = false
		r := httptest.NewRequest("GET", "/", nil)
		if c.user != nil {
			r = r.WithContext(WithUser(r.Context(), *c.user))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != c.status || reached != c.pass {
			t.Errorf("user %+v: %d, reached %v", c.user, rec.Code, reached)
		}
	}
}
