package botguard

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/store/kvstore"
)

const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36"

var masterKey = bytes.Repeat([]byte{7}, 32)

func newGuard(t *testing.T, opts ...Option) *Guard {
	t.Helper()
	store := kvstore.NewMemory()
	t.Cleanup(store.Stop)
	g, err := New(store, masterKey, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func ok200(w http.ResponseWriter, r *http.Request) {
	if v, ok := FromContext(r.Context()); ok {
		w.Header().Set("X-Score", strings.Join(v.Reasons, ","))
	}
	w.WriteHeader(http.StatusOK)
}

func issue(t *testing.T, g *Guard, fp string) Grant {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/_botguard/token", nil)
	grant, err := g.IssueToken(req, fp)
	if err != nil {
		t.Fatal(err)
	}
	return grant
}

func humanPayload(fp string) Payload {
	return Payload{
		TS:          time.Now().UnixMilli(),
		Fingerprint: fp,
		Behavior:    Behavior{Moves: 80, Clicks: 2, DwellMs: 5000, Straightness: 620, SpeedCV: 700},
	}
}

func signed(t *testing.T, method, target, body string, grant Grant, p Payload) *http.Request {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	var req *http.Request
	if rd != nil {
		req = httptest.NewRequest(method, target, rd)
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	req.Header.Set("User-Agent", browserUA)
	if err := SignRequest(req, grant, p); err != nil {
		t.Fatal(err)
	}
	return req
}

func serve(g *Guard, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	g.Middleware()(http.HandlerFunc(ok200)).ServeHTTP(rec, req)
	return rec
}

func TestHumanRequestAllowedAndBodyPreserved(t *testing.T) {
	g := newGuard(t)
	grant := issue(t, g, "fp1")
	req := signed(t, http.MethodPost, "/api/items?b=2&a=1&a=0", `{"x":1}`, grant, humanPayload("fp1"))

	var got []byte
	h := g.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		got = buf.Bytes()
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	if string(got) != `{"x":1}` {
		t.Fatalf("body not restored: %q", got)
	}
}

func TestTamperingRejected(t *testing.T) {
	g := newGuard(t)
	grant := issue(t, g, "fp1")
	cases := map[string]func(r *http.Request){
		"query": func(r *http.Request) { r.URL.RawQuery = "a=999" },
		"path":  func(r *http.Request) { r.URL.Path = "/api/admin" },
		"body":  func(r *http.Request) { r.Body = http.NoBody },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := signed(t, http.MethodPost, "/api/items?a=1", `{"x":1}`, grant, humanPayload("fp1"))
			mutate(req)
			if rec := serve(g, req); rec.Code != http.StatusForbidden {
				t.Fatalf("got %d, want 403", rec.Code)
			}
		})
	}
}

func TestReplayRejected(t *testing.T) {
	g := newGuard(t)
	grant := issue(t, g, "fp1")
	req := signed(t, http.MethodGet, "/api/items", "", grant, humanPayload("fp1"))
	sig := req.Header.Get("X-Guard-Sign")

	if rec := serve(g, req); rec.Code != http.StatusOK {
		t.Fatalf("first: got %d", rec.Code)
	}
	again := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	again.Header.Set("User-Agent", browserUA)
	again.Header.Set("X-Guard-Token", grant.Token)
	again.Header.Set("X-Guard-Sign", sig)
	if rec := serve(g, again); rec.Code != http.StatusForbidden {
		t.Fatalf("replay: got %d, want 403", rec.Code)
	}
}

func TestTokenAndTimestampFailuresAskForRefresh(t *testing.T) {
	g := newGuard(t)
	grant := issue(t, g, "fp1")

	stale := humanPayload("fp1")
	stale.TS -= (2 * time.Minute).Milliseconds()
	reqs := map[string]*http.Request{
		"stale_ts": signed(t, http.MethodGet, "/x", "", grant, stale),
		"no_token": httptest.NewRequest(http.MethodGet, "/x", nil),
		"bad_token": func() *http.Request {
			r := signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp1"))
			r.Header.Set("X-Guard-Token", "AAAA"+grant.Token[4:])
			return r
		}(),
	}
	for name, req := range reqs {
		t.Run(name, func(t *testing.T) {
			rec := serve(g, req)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "token_required") {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}

	short := newGuard(t, WithTokenTTL(-time.Second))
	expired := issue(t, short, "fp1")
	v := short.evaluate(signed(t, http.MethodGet, "/x", "", expired, humanPayload("fp1")), time.Now())
	if v.Failure != FailTokenExpired {
		t.Fatalf("got %q", v.Failure)
	}
}

func TestSessionKeyBoundToToken(t *testing.T) {
	g := newGuard(t)
	a, b := issue(t, g, "fp1"), issue(t, g, "fp1")
	req := signed(t, http.MethodGet, "/x", "", Grant{Token: a.Token, Key: b.Key}, humanPayload("fp1"))
	if rec := serve(g, req); rec.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rec.Code)
	}
}

func TestHighRiskBlocked(t *testing.T) {
	g := newGuard(t)
	grant := issue(t, g, "fp1")
	p := humanPayload("fp1")
	p.Flags = FlagWebdriver | FlagHeadlessUA
	rec := serve(g, signed(t, http.MethodGet, "/x", "", grant, p))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "denied") {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestBotUserAgentDetectedServerSide(t *testing.T) {
	g := newGuard(t)
	grant := issue(t, g, "fp1")
	req := signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp1"))
	req.Header.Set("User-Agent", "python-requests/2.31")
	v := g.evaluate(req, time.Now())
	if v.Failure != "" || v.Score < 60 {
		t.Fatalf("verdict %+v", v)
	}
}

func TestMediumRiskChallengeThenPoW(t *testing.T) {
	g := newGuard(t, WithPoW(8, time.Minute))
	grant := issue(t, g, "fp1")
	// 指纹与令牌不一致 → 40 分，触发挑战
	rec := serve(g, signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp-other")))
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		Pow Challenge `json:"pow"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	solution := SolveChallenge(resp.Pow)

	req := signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp-other"))
	req.Header.Set("X-Guard-PoW", solution)
	if rec := serve(g, req); rec.Code != http.StatusOK {
		t.Fatalf("with pow: got %d %s", rec.Code, rec.Body)
	}
	// 通过后令牌在 passTTL 内免挑战
	if rec := serve(g, signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp-other"))); rec.Code != http.StatusOK {
		t.Fatalf("after pass: got %d", rec.Code)
	}
}

func TestPoWRejectsForgedAndReused(t *testing.T) {
	g := newGuard(t, WithPoW(8, time.Minute))
	ctx := t.Context()
	now := time.Now()
	c := g.NewChallenge("tok-a")
	sol := SolveChallenge(c)

	if g.verifyPoW(ctx, sol, "tok-b", now) {
		t.Fatal("challenge accepted for another token")
	}
	if !g.verifyPoW(ctx, sol, "tok-a", now) {
		t.Fatal("valid solution rejected")
	}
	if g.verifyPoW(ctx, sol, "tok-a", now) {
		t.Fatal("solution reused")
	}
	forged := c
	forged.Bits = 0
	enc, _, _ := strings.Cut(c.Challenge, ".")
	forged.Challenge = enc + ".AAAAAAAAAAAAAAAAAAAAAA"
	if g.verifyPoW(ctx, SolveChallenge(forged), "tok-a", now) {
		t.Fatal("forged challenge accepted")
	}
}

func TestDeceiveHandler(t *testing.T) {
	honeypot := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"items":[]}`))
	})
	g := newGuard(t, WithDeceive(honeypot))
	grant := issue(t, g, "fp1")
	p := humanPayload("fp1")
	p.Flags = FlagWebdriver | FlagNativeTampered
	rec := serve(g, signed(t, http.MethodGet, "/x", "", grant, p))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"items":[]}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestMonitorAndOffModes(t *testing.T) {
	var seen *Verdict
	g := newGuard(t, WithOnVerdict(func(_ *http.Request, v *Verdict) { seen = v }))
	g.SetMode(ModeMonitor)
	if rec := serve(g, httptest.NewRequest(http.MethodGet, "/x", nil)); rec.Code != http.StatusOK {
		t.Fatalf("monitor: got %d", rec.Code)
	}
	if seen == nil || seen.Failure != FailTokenMissing {
		t.Fatalf("monitor verdict %+v", seen)
	}
	seen = nil
	g.SetMode(ModeOff)
	if rec := serve(g, httptest.NewRequest(http.MethodGet, "/x", nil)); rec.Code != http.StatusOK || seen != nil {
		t.Fatalf("off: got %d, verdict %+v", rec.Code, seen)
	}
}

func TestTokenRateLimitTriggersChallenge(t *testing.T) {
	g := newGuard(t, WithRateLimits(PerToken(3, time.Minute)))
	grant := issue(t, g, "fp1")
	var last *httptest.ResponseRecorder
	for range 4 {
		last = serve(g, signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp1")))
	}
	if last.Code != http.StatusPreconditionRequired {
		t.Fatalf("got %d", last.Code)
	}
}

func TestRotatingFingerprintStillLimitedPerToken(t *testing.T) {
	var seen *Verdict
	g := newGuard(t,
		WithRateLimits(PerToken(2, time.Minute), PerFingerprint(2, time.Minute)),
		WithOnVerdict(func(_ *http.Request, v *Verdict) { seen = v }))
	grant := issue(t, g, "")
	for i := range 3 {
		serve(g, signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp-"+string(rune('a'+i)))))
	}
	if seen.Signals == nil || !seen.Signals.RateLimited || seen.Signals.RateExceeded[0] != "token" {
		t.Fatalf("signals %+v", seen.Signals)
	}
	if seen.Signals.RateCounts["fingerprint"] != 1 {
		t.Fatalf("fingerprint count = %d", seen.Signals.RateCounts["fingerprint"])
	}
}

func TestIssueRateLimitAndGate(t *testing.T) {
	g := newGuard(t, WithIssueRateLimits(PerIP(2, time.Minute)), WithIssueGate(DenyBotUserAgent))
	post := func(ua string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/t", strings.NewReader(`{"fp":"abc"}`))
		req.Header.Set("User-Agent", ua)
		rec := httptest.NewRecorder()
		g.TokenHandler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post("curl/8.4.0"); rec.Code != http.StatusForbidden {
		t.Fatalf("bot ua: got %d", rec.Code)
	}
	for i := range 2 {
		if rec := post(browserUA); rec.Code != http.StatusOK {
			t.Fatalf("issue#%d: got %d", i, rec.Code)
		}
	}
	rec := post(browserUA)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("over limit: got %d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	g.SetMode(ModeMonitor)
	if rec := post(browserUA); rec.Code != http.StatusOK {
		t.Fatalf("monitor mode should not enforce issue limits: got %d", rec.Code)
	}
}

func TestMaxChallengesEscalates(t *testing.T) {
	g := newGuard(t, WithMaxChallenges(2))
	grant := issue(t, g, "fp1")
	codes := make([]int, 0, 3)
	for range 3 {
		codes = append(codes, serve(g, signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp-other"))).Code)
	}
	want := []int{http.StatusPreconditionRequired, http.StatusPreconditionRequired, http.StatusForbidden}
	for i := range want {
		if codes[i] != want[i] {
			t.Fatalf("codes = %v, want %v", codes, want)
		}
	}
}

func TestScaledPoWDifficulty(t *testing.T) {
	g := newGuard(t, WithPoWDifficulty(ScaledPoW(4, 9, 10)))
	if c := g.ChallengeFor(&Verdict{TokenID: "t", Score: 40}); c.Bits != 8 {
		t.Fatalf("score 40 bits = %d", c.Bits)
	}
	if c := g.ChallengeFor(&Verdict{TokenID: "t", Score: 200}); c.Bits != 9 {
		t.Fatalf("capped bits = %d", c.Bits)
	}
	if c := newGuard(t, WithPoWDifficulty(func(*Verdict) int { return 99 })).ChallengeFor(&Verdict{}); c.Bits != maxPoWBits {
		t.Fatalf("clamped bits = %d", c.Bits)
	}
}

func TestIPBindingGranularity(t *testing.T) {
	g := newGuard(t, WithIPBinding(32, 0))
	if got := g.ipPrefix("203.0.113.7"); got != "203.0.113.7/32" {
		t.Fatalf("v4 = %q", got)
	}
	if got := g.ipPrefix("2001:db8::1"); got != "" {
		t.Fatalf("v6 binding should be off, got %q", got)
	}
}

func TestTrustedProxyIP(t *testing.T) {
	fn, err := TrustedProxyIP("", "10.0.0.0/8", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, remote, xff, want string
	}{
		{"untrusted peer ignores header", "198.51.100.9:1234", "1.1.1.1", "198.51.100.9"},
		{"spoofed leftmost ignored", "10.0.0.5:443", "6.6.6.6, 203.0.113.8", "203.0.113.8"},
		{"skip chained proxies", "10.0.0.5:443", "203.0.113.8, 10.1.1.1, 192.0.2.1", "203.0.113.8"},
		{"no header falls back to peer", "10.0.0.5:443", "", "10.0.0.5"},
		{"garbage stops at last trusted hop", "10.0.0.5:443", "203.0.113.8, not-an-ip", "10.0.0.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if got := fn(r); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := TrustedProxyIP(""); err == nil {
		t.Fatal("empty trusted list accepted")
	}
	if _, err := TrustedProxyIP("", "not-a-cidr"); err == nil {
		t.Fatal("invalid cidr accepted")
	}
}

func TestOptionValidation(t *testing.T) {
	store := kvstore.NewMemory()
	defer store.Stop()
	bad := map[string]Option{
		"pow bits":     WithPoW(0, time.Minute),
		"ip bits":      WithIPBinding(33, 48),
		"thresholds":   WithThresholds(80, 70),
		"rate name":    WithRateLimits(RateLimit{Name: "Bad Name", Limit: 1, Window: time.Second, Key: func(*http.Request, *Signals) string { return "" }}),
		"rate nil key": WithRateLimits(RateLimit{Name: "x", Limit: 1, Window: time.Second}),
		"dup rate":     WithIssueRateLimits(PerIP(1, time.Minute), PerIP(2, time.Minute)),
	}
	for name, opt := range bad {
		if _, err := New(store, masterKey, opt); err == nil {
			t.Fatalf("%s: invalid option accepted", name)
		}
	}
}

func TestKeyRotation(t *testing.T) {
	old := newGuard(t)
	grant := issue(t, old, "fp1")

	newKey := bytes.Repeat([]byte{9}, 32)
	store := kvstore.NewMemory()
	t.Cleanup(store.Stop)
	g, err := New(store, newKey, WithPreviousKeys(masterKey))
	if err != nil {
		t.Fatal(err)
	}
	if rec := serve(g, signed(t, http.MethodGet, "/x", "", grant, humanPayload("fp1"))); rec.Code != http.StatusOK {
		t.Fatalf("old token after rotation: got %d %s", rec.Code, rec.Body)
	}
}

func TestTokenHandler(t *testing.T) {
	g := newGuard(t)
	rec := httptest.NewRecorder()
	g.TokenHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/t", strings.NewReader(`{"fp":"abc"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
	var resp struct {
		Token string `json:"token"`
		Key   string `json:"key"`
		Exp   int64  `json:"exp"`
		Now   int64  `json:"now"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	key, err := base64.RawURLEncoding.DecodeString(resp.Key)
	if err != nil || len(key) != 32 || resp.Token == "" || resp.Exp <= time.Now().Unix() {
		t.Fatalf("bad grant %+v", resp)
	}
	claims, _, err := g.openToken(resp.Token)
	if err != nil || claims.Fingerprint != "abc" || claims.IPNet != "192.0.2.0/24" {
		t.Fatalf("claims %+v err %v", claims, err)
	}
}

func TestCanonicalDigestMatchesJSRules(t *testing.T) {
	q, _ := url.ParseQuery("z=1&a=hello+world&a=%E4%B8%AD&k=*~'()!")
	got := CanonicalDigest("post", "/a b", q, nil)
	want := CanonicalDigest("POST", "/a b", url.Values{"k": {"*~'()!"}, "a": {"中", "hello world"}, "z": {"1"}}, []byte{})
	if !bytes.Equal(got, want) {
		t.Fatal("digest should be order-insensitive and method case-insensitive")
	}
	if s := uriComponent("a b/中*~"); s != "a%20b%2F%E4%B8%AD*~" {
		t.Fatalf("uriComponent = %s", s)
	}
}

// xorMACCipher 是测试用魔改算法：明文按密钥异或，尾部 32 字节是 HMAC-SHA256(aad||明文)。
type xorMACCipher struct{}

func (xorMACCipher) ID() string { return "x1" }

func (xorMACCipher) Seal(key, plaintext, aad []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, errors.New("empty key")
	}
	out := make([]byte, len(plaintext), len(plaintext)+sha256.Size)
	for i := range plaintext {
		out[i] = plaintext[i] ^ key[i%len(key)]
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(aad)
	mac.Write(plaintext)
	return mac.Sum(out), nil
}

func (xorMACCipher) Open(key, sealed, aad []byte) ([]byte, error) {
	if len(key) == 0 || len(sealed) < sha256.Size {
		return nil, errors.New("bad seal")
	}
	body, tag := sealed[:len(sealed)-sha256.Size], sealed[len(sealed)-sha256.Size:]
	plain := make([]byte, len(body))
	for i := range body {
		plain[i] = body[i] ^ key[i%len(key)]
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(aad)
	mac.Write(plain)
	if !hmac.Equal(mac.Sum(nil), tag) {
		return nil, errors.New("bad seal")
	}
	return plain, nil
}

type badIDCipher struct{}

func (badIDCipher) ID() string                          { return "has.dot" }
func (badIDCipher) Seal(_, _, _ []byte) ([]byte, error) { return nil, nil }
func (badIDCipher) Open(_, _, _ []byte) ([]byte, error) { return nil, nil }

func TestCustomCipherAcceptedAlongsideV1(t *testing.T) {
	g := newGuard(t, WithCipher(xorMACCipher{}), WithAcceptCiphers(AESGCM))
	grant := issue(t, g, "fp1")

	req := httptest.NewRequest(http.MethodPost, "/api/items?a=1", strings.NewReader(`{"x":1}`))
	req.Header.Set("User-Agent", browserUA)
	if err := g.SignRequest(req, grant, humanPayload("fp1")); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(req.Header.Get("X-Guard-Sign"), "x1.") {
		t.Fatalf("sign = %s", req.Header.Get("X-Guard-Sign"))
	}
	if rec := serve(g, req); rec.Code != http.StatusOK {
		t.Fatalf("custom cipher: got %d %s", rec.Code, rec.Body)
	}

	legacy := signed(t, http.MethodGet, "/api/items", "", grant, humanPayload("fp1"))
	if !strings.HasPrefix(legacy.Header.Get("X-Guard-Sign"), "v1.") {
		t.Fatal("package SignRequest should stay on v1")
	}
	if rec := serve(g, legacy); rec.Code != http.StatusOK {
		t.Fatalf("accepted v1: got %d %s", rec.Code, rec.Body)
	}

	unknown := signed(t, http.MethodGet, "/api/items", "", grant, humanPayload("fp1"))
	unknown.Header.Set("X-Guard-Sign", "zz."+unknown.Header.Get("X-Guard-Sign")[3:])
	if rec := serve(g, unknown); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown cipher: got %d", rec.Code)
	}
}

func TestCipherRegistration(t *testing.T) {
	store := kvstore.NewMemory()
	defer store.Stop()
	if _, err := New(store, masterKey, WithCipher(badIDCipher{})); err == nil {
		t.Fatal("invalid id accepted")
	}
	if _, err := New(store, masterKey, WithCipher(xorMACCipher{}), WithAcceptCiphers(xorMACCipher{})); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if _, err := New(store, masterKey, WithAcceptCiphers(nil)); err == nil {
		t.Fatal("nil cipher accepted")
	}
}

func TestSkipPrefixes(t *testing.T) {
	g := newGuard(t, WithSkipPrefixes("/healthz"))
	if rec := serve(g, httptest.NewRequest(http.MethodGet, "/healthz", nil)); rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
}
