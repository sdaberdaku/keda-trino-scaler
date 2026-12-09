package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
)

// seenRequest is one request the fake received, of any method.
type seenRequest struct {
	method string
	header http.Header
	text   string // method, URL, headers and body, for "this value never arrived" checks
}

// tap records every request f receives. Call it before the first request.
func tap(f *fake) func() []seenRequest {
	var mu sync.Mutex
	var got []seenRequest
	inner := f.Config.Handler
	f.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		mu.Lock()
		got = append(got, seenRequest{r.Method, r.Header.Clone(), r.Method + " " + r.URL.String() + "\n" + headerText(r.Header) + string(body)})
		mu.Unlock()
		inner.ServeHTTP(w, r)
	})
	return func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenRequest(nil), got...)
	}
}

func headerText(h http.Header) string {
	var b strings.Builder
	for k, v := range h {
		b.WriteString(k + ": " + strings.Join(v, ",") + "\n")
	}
	return b.String()
}

// pki is a throwaway certificate authority.
type pki struct {
	cert   *x509.Certificate
	key    *ecdsa.PrivateKey
	caPEM  []byte
	serial int64
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &pki{cert: cert, key: key, caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), serial: 1}
}

// issue returns a certificate and key (PEM) for 127.0.0.1 signed by the CA.
func (p *pki) issue(t *testing.T, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p.serial++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(p.serial), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.cert, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// tlsFake is a TLS fake whose certificate is signed by the CA; with
// requireClientCert it also verifies client certificates against the CA.
func (p *pki) tlsFake(t *testing.T, requireClientCert bool) *fake {
	t.Helper()
	certPEM, keyPEM := p.issue(t, x509.ExtKeyUsageServerAuth)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return fakeTrinoWith(t, true, func(s *httptest.Server) {
		s.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
		if requireClientCert {
			s.TLS.ClientAuth = tls.RequireAndVerifyClientCert
			s.TLS.ClientCAs = x509.NewCertPool()
			s.TLS.ClientCAs.AppendCertsFromPEM(p.caPEM)
		}
	}, value("bigint", 3))
}

func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// envFor is a valid environment, with extra name/value pairs added.
func envFor(extra ...string) map[string]string {
	m := map[string]string{"TRINO_USERNAME": "keda", "TRINO_ALLOWED_HOSTS": "127.0.0.1"}
	for i := 0; i < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

// scalerFromEnv builds a Scaler the way main does.
func scalerFromEnv(t *testing.T, m map[string]string) *Scaler {
	t.Helper()
	cfg, _, err := loadConfig(env(m))
	if err != nil {
		t.Fatal(err)
	}
	return NewScaler(cfg)
}

// scalerTrusting is scalerFromEnv for a fake with httptest's own certificate:
// without CA settings of its own the Scaler trusts that certificate.
func scalerTrusting(t *testing.T, f *fake, m map[string]string) *Scaler {
	t.Helper()
	cfg, _, err := loadConfig(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = f.Client()
	}
	return NewScaler(cfg)
}

func TestAccessTokenFromEnv(t *testing.T) {
	f := fakeTrino(t, true, value("bigint", 1))
	s := scalerTrusting(t, f, envFor("TRINO_ACCESS_TOKEN", "tok-env"))
	if _, err := getMetric(t, s, meta(f)); err != nil {
		t.Fatal(err)
	}
	if got := f.posts[0].header.Get("Authorization"); got != "Bearer tok-env" {
		t.Fatalf("Authorization = %q", got)
	}
	if f.posts[0].header.Get("X-Trino-User") != "keda" {
		t.Errorf("the session user is lost")
	}
}

func TestAccessTokenFileIsReadForEveryQuery(t *testing.T) {
	f := fakeTrino(t, true, value("bigint", 1))
	path := writeFile(t, "token", []byte("  tok-one\n"))
	s := scalerTrusting(t, f, envFor("TRINO_ACCESS_TOKEN_FILE", path))
	s.ttl = 20 * time.Millisecond
	m := meta(f)
	if _, err := getMetric(t, s, m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("tok-two"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if _, err := getMetric(t, s, m); err != nil {
		t.Fatal(err)
	}
	if f.queries() != 2 {
		t.Fatalf("queries = %d", f.queries())
	}
	for i, want := range []string{"Bearer tok-one", "Bearer tok-two"} {
		if got := f.posts[i].header.Get("Authorization"); got != want {
			t.Errorf("query %d: Authorization = %q, want %q", i+1, got, want)
		}
	}
}

func TestAccessTokenFileProblems(t *testing.T) {
	empty := writeFile(t, "empty", []byte(" \n"))
	missing := filepath.Join(t.TempDir(), "missing")
	for name, path := range map[string]string{"empty": empty, "missing": missing} {
		t.Run(name, func(t *testing.T) {
			f := fakeTrino(t, true, value("bigint", 1))
			s := scalerTrusting(t, f, envFor("TRINO_ACCESS_TOKEN_FILE", path))
			_, err := getMetric(t, s, meta(f))
			wantCode(t, err, codes.Unavailable)
			if !strings.Contains(err.Error(), path) {
				t.Fatalf("error does not name the file: %v", err)
			}
			if f.queries() != 0 {
				t.Fatal("a request reached Trino without a token")
			}
		})
	}
}

func TestClientCertificate(t *testing.T) {
	ca := newPKI(t)
	f := ca.tlsFake(t, true)
	certPEM, keyPEM := ca.issue(t, x509.ExtKeyUsageClientAuth)
	caFile := writeFile(t, "ca.pem", ca.caPEM)
	base := envFor("TRINO_CA_FILE", caFile)

	with := envFor("TRINO_CA_FILE", caFile,
		"TRINO_CLIENT_CERT_FILE", writeFile(t, "tls.crt", certPEM), "TRINO_CLIENT_KEY_FILE", writeFile(t, "tls.key", keyPEM))
	got, err := getMetric(t, scalerFromEnv(t, with), meta(f))
	if err != nil || got != 3 {
		t.Fatalf("with a client certificate: %v, %v", got, err)
	}
	_, err = getMetric(t, scalerFromEnv(t, base), meta(f, "queryTimeout", "2s"))
	wantCode(t, err, codes.Unavailable)
}

func TestCustomCA(t *testing.T) {
	ca := newPKI(t)
	f := ca.tlsFake(t, false)
	// No TRINO_CA_FILE: loadConfig leaves the default roots, which do not know the test CA.
	_, err := getMetric(t, scalerFromEnv(t, envFor()), meta(f, "queryTimeout", "2s"))
	wantCode(t, err, codes.Unavailable)
	// With the CA file the same server is trusted.
	got, err := getMetric(t, scalerFromEnv(t, envFor("TRINO_CA_FILE", writeFile(t, "ca.pem", ca.caPEM))), meta(f))
	if err != nil || got != 3 {
		t.Fatalf("with TRINO_CA_FILE: %v, %v", got, err)
	}
}

func TestExtraHeaders(t *testing.T) {
	f := fakeTrino(t, true, value("bigint", 1))
	seen := tap(f)
	s := scalerTrusting(t, f, envFor("TRINO_EXTRA_HEADERS", "X-Team: data\n\n  X-Gateway-Key :  k-123 \n"))
	if _, err := getMetric(t, s, meta(f)); err != nil {
		t.Fatal(err)
	}
	reqs := seen()
	if len(reqs) < 2 {
		t.Fatalf("saw %d requests, want the statement and a follow-up", len(reqs))
	}
	for _, r := range reqs {
		if r.header.Get("X-Team") != "data" || r.header.Get("X-Gateway-Key") != "k-123" {
			t.Errorf("%s lacks the extra headers: %v", r.method, r.header)
		}
	}
	if reqs[0].method != http.MethodPost || reqs[1].method != http.MethodGet {
		t.Errorf("methods = %s, %s", reqs[0].method, reqs[1].method)
	}
}

func TestExtraHeadersErrors(t *testing.T) {
	for name, tc := range map[string]struct{ in, names string }{
		"Host":          {"Host: example.com", "Host"},
		"Authorization": {"X-A: 1\nauthorization: Bearer hunter2", "authorization"},
		"X-Trino":       {"x-trino-user: someone-else", "x-trino-user"},
		"no colon":      {"X-A: 1\nhunter2 is not a header", "line 2"},
		"empty name":    {": hunter2", "line 1"},
		"parentheses":   {"X-(a): hunter2", "X-(a)"},
		"NUL in name":   {"X-A\x00B: hunter2", "X-A"},
		"CR in value":   {"X-Key: hunter2\rmore", "X-Key"},
		"DEL in value":  {"X-Key: hunter2\x7f", "X-Key"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := loadConfig(env(envFor("TRINO_EXTRA_HEADERS", tc.in)))
			if err == nil || !strings.Contains(err.Error(), "TRINO_EXTRA_HEADERS") || !strings.Contains(err.Error(), tc.names) {
				t.Fatalf("err = %v, want it to name TRINO_EXTRA_HEADERS and %q", err, tc.names)
			}
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "example.com") {
				t.Fatalf("a value is in the error: %v", err)
			}
		})
	}
}

func TestLoadConfigErrorsNewInputs(t *testing.T) {
	badCA := writeFile(t, "bad.pem", []byte("not a certificate"))
	for name, tc := range map[string]struct {
		env  map[string]string
		want []string
	}{
		"both token forms": {envFor("TRINO_ACCESS_TOKEN", "t0k", "TRINO_ACCESS_TOKEN_FILE", "/x"), []string{"TRINO_ACCESS_TOKEN", "TRINO_ACCESS_TOKEN_FILE"}},
		"cert only":        {envFor("TRINO_CLIENT_CERT_FILE", "/c"), []string{"TRINO_CLIENT_CERT_FILE", "TRINO_CLIENT_KEY_FILE"}},
		"key only":         {envFor("TRINO_CLIENT_KEY_FILE", "/k"), []string{"TRINO_CLIENT_CERT_FILE", "TRINO_CLIENT_KEY_FILE"}},
		"CA missing":       {envFor("TRINO_CA_FILE", filepath.Join(t.TempDir(), "none")), []string{"TRINO_CA_FILE"}},
		"CA not PEM":       {envFor("TRINO_CA_FILE", badCA), []string{"TRINO_CA_FILE", badCA}},
		"password+token":   {envFor("TRINO_PASSWORD", "pw-value", "TRINO_ACCESS_TOKEN", "t0k"), []string{"TRINO_PASSWORD", "TRINO_ACCESS_TOKEN"}},
		"password+file":    {envFor("TRINO_PASSWORD", "pw-value", "TRINO_ACCESS_TOKEN_FILE", "/x"), []string{"TRINO_PASSWORD", "TRINO_ACCESS_TOKEN_FILE"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := loadConfig(env(tc.env))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
			for _, secret := range []string{"pw-value", "t0k"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error leaks %q: %v", secret, err)
				}
			}
		})
	}
}

func TestSecretsNeedHTTPS(t *testing.T) {
	for name, cfg := range map[string]Config{
		"password":      {Password: "s3cret"},
		"token":         {AccessToken: "t0k"},
		"token file":    {AccessTokenFile: "/run/token"},
		"client cert":   {ClientCertFile: "/run/tls.crt"},
		"extra headers": {ExtraHeaders: http.Header{"X-Key": {"k-123"}}},
		"oauth2":        {OAuth2ClientID: "c", OAuth2ClientSecret: "s", OAuth2TokenEndpoint: "https://idp.example.com/token"},
		"kerberos":      {KerberosPrincipal: "keda"},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakeTrino(t, false, value("bigint", 1))
			_, err := getMetric(t, newScaler(f, cfg), meta(f))
			wantCode(t, err, codes.InvalidArgument)
			if !strings.Contains(err.Error(), "HTTPS") {
				t.Fatalf("message does not name HTTPS: %v", err)
			}
			if f.queries() != 0 {
				t.Fatal("a secret-bearing request went over http")
			}
		})
	}
}

func TestNoSecretInLogs(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	for _, rep := range []reply{one("bigint", 1), {err: "boom"}} {
		f := fakeTrino(t, true, func(int, string) reply { return rep })
		s := scalerTrusting(t, f, envFor("TRINO_ACCESS_TOKEN", "tok-in-logs", "TRINO_EXTRA_HEADERS", "X-Key: header-value-in-logs"))
		getMetric(t, s, meta(f))
		// A rejected trigger is logged too.
		s.GetMetricSpec(context.Background(), ref(meta(f, "serverAddress", "https://elsewhere.example.com")))
	}
	out := buf.String()
	if !strings.Contains(out, "trino query") {
		t.Fatalf("nothing was logged: %q", out)
	}
	for _, secret := range []string{"tok-in-logs", "header-value-in-logs"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaks %q: %s", secret, out)
		}
	}
}

// routedClient sends each connection to the address its host name maps to, so
// tests can use several host names; any other host fails to dial. The test
// certificates are for 127.0.0.1, so verification is off.
func routedClient(routes map[string]string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			target, ok := routes[host]
			if !ok {
				return nil, fmt.Errorf("test dial to unexpected host %q", host)
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
}

const (
	oauthTrinoURL = "https://trino.example.com"
	oauthIdpURL   = "https://idp.example.com/oauth/token"
)

// oauthFixture is a fake token endpoint and a fake Trino that rejects any
// request without the issued token, the way Trino 484 challenges a client:
// 401 with a Bearer challenge naming x_token_endpoint.
type oauthFixture struct {
	f       *fake
	seen    func() []seenRequest
	idpForm func() url.Values
	idpHits func() int
	revoke  func(token string) // the fake Trino rejects this token from now on
	env     map[string]string
	routes  map[string]string // host name -> address, for routedClient
	client  *http.Client
}

func newOAuthFixture(t *testing.T, idpStatus int) *oauthFixture {
	t.Helper()
	var mu sync.Mutex
	var form url.Values
	hits := 0
	revoked := ""
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		mu.Lock()
		form, hits = r.PostForm, hits+1
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(idpStatus)
		if idpStatus != http.StatusOK {
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
			return
		}
		tok := "issued-token"
		if hits > 1 {
			tok = fmt.Sprintf("issued-token-%d", hits)
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 300})
	}))
	t.Cleanup(idp.Close)

	f := fakeTrino(t, true, value("bigint", 5))
	mux := f.Config.Handler
	f.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		ok := strings.HasPrefix(tok, "issued-token") && tok != revoked
		mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer x_token_endpoint="`+oauthIdpURL+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
	seen := tap(f)
	o := &oauthFixture{
		f: f, seen: seen,
		idpForm: func() url.Values { mu.Lock(); defer mu.Unlock(); return form },
		idpHits: func() int { mu.Lock(); defer mu.Unlock(); return hits },
		revoke:  func(tok string) { mu.Lock(); revoked = tok; mu.Unlock() },
		env: envFor("TRINO_ALLOWED_HOSTS", "trino.example.com",
			"TRINO_OAUTH2_CLIENT_ID", "keda-client", "TRINO_OAUTH2_CLIENT_SECRET", "idp-secret-value",
			"TRINO_OAUTH2_TOKEN_ENDPOINT", oauthIdpURL, "TRINO_OAUTH2_SCOPE", "trino.query"),
	}
	o.routes = map[string]string{"trino.example.com": f.Listener.Addr().String(), "idp.example.com": idp.Listener.Addr().String()}
	o.client = routedClient(o.routes)
	return o
}

func (o *oauthFixture) scaler(t *testing.T) *Scaler {
	t.Helper()
	cfg, _, err := loadConfig(env(o.env))
	if err != nil {
		t.Fatal(err)
	}
	cfg.HTTPClient = o.client
	return NewScaler(cfg)
}

func TestOAuth2ClientCredentials(t *testing.T) {
	o := newOAuthFixture(t, http.StatusOK)
	got, err := getMetric(t, o.scaler(t), meta(o.f, "serverAddress", oauthTrinoURL))
	if err != nil || got != 5 {
		t.Fatalf("got %v, %v", got, err)
	}
	form := o.idpForm()
	for k, want := range map[string]string{"grant_type": "client_credentials", "client_id": "keda-client", "client_secret": "idp-secret-value", "scope": "trino.query"} {
		if form.Get(k) != want {
			t.Errorf("token request %s = %q, want %q", k, form.Get(k), want)
		}
	}
	reqs := o.seen()
	if len(reqs) < 3 || reqs[0].header.Get("Authorization") != "" {
		t.Fatalf("the first request must go out without a token, then be retried: %d requests", len(reqs))
	}
	if got := o.f.posts[0].header.Get("Authorization"); got != "Bearer issued-token" {
		t.Errorf("Authorization = %q", got)
	}
	for _, r := range reqs {
		if strings.Contains(r.text, "idp-secret-value") {
			t.Errorf("the client secret reached Trino: %s", r.text)
		}
	}
}

func TestOAuth2TokenEndpointIsReachableButNothingElse(t *testing.T) {
	o := newOAuthFixture(t, http.StatusOK)
	if _, err := getMetric(t, o.scaler(t), meta(o.f, "serverAddress", oauthTrinoURL)); err != nil {
		t.Fatalf("the token endpoint host is not in TRINO_ALLOWED_HOSTS and must still be reachable: %v", err)
	}
	if o.idpHits() != 1 {
		t.Fatalf("token endpoint hits = %d", o.idpHits())
	}
	// A nextUri to another host, or to the token endpoint host but not its URL, is refused.
	for _, next := range []string{"https://other.example.com/v1/statement/executing/q1/0", "https://idp.example.com/v1/statement/executing/q1/0", oauthIdpURL} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer issued-token") {
				w.Header().Set("WWW-Authenticate", `Bearer x_token_endpoint="`+oauthIdpURL+`"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": "q1", "nextUri": next, "stats": map[string]any{"state": "QUEUED"}})
		}))
		t.Cleanup(srv.Close)
		cfg, _, _ := loadConfig(env(o.env))
		cfg.HTTPClient = routedClient(map[string]string{"trino.example.com": srv.Listener.Addr().String(), "idp.example.com": o.routes["idp.example.com"]})
		_, err := getMetric(t, NewScaler(cfg), meta(o.f, "serverAddress", oauthTrinoURL))
		wantCode(t, err, codes.Unavailable)
		if !strings.Contains(err.Error(), "not in the allowed hosts") {
			t.Errorf("nextUri %s: error %v", next, err)
		}
	}
}

func TestOAuth2FailureIsUnavailable(t *testing.T) {
	o := newOAuthFixture(t, http.StatusUnauthorized)
	_, err := getMetric(t, o.scaler(t), meta(o.f, "serverAddress", oauthTrinoURL))
	wantCode(t, err, codes.Unavailable)
	if strings.Contains(err.Error(), "idp-secret-value") {
		t.Fatalf("the client secret is in the error: %v", err)
	}
	if o.f.queries() != 0 {
		t.Fatal("a query reached Trino without a token")
	}
}

func TestKerberosIsPassedToTheClient(t *testing.T) {
	cfg, _, err := loadConfig(env(envFor(
		"TRINO_KERBEROS_KEYTAB_FILE", "/etc/keytab/keytab", "TRINO_KERBEROS_PRINCIPAL", "keda@EXAMPLE.COM",
		"TRINO_KERBEROS_REALM", "EXAMPLE.COM", "TRINO_KERBEROS_CONFIG_FILE", "/etc/krb5/krb5.conf",
		"TRINO_KERBEROS_SERVICE_NAME", "trino-svc")))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{KerberosKeytabFile: "/etc/keytab/keytab", KerberosPrincipal: "keda@EXAMPLE.COM", KerberosRealm: "EXAMPLE.COM",
		KerberosConfigFile: "/etc/krb5/krb5.conf", KerberosServiceName: "trino-svc"}
	if cfg.KerberosKeytabFile != want.KerberosKeytabFile || cfg.KerberosPrincipal != want.KerberosPrincipal || cfg.KerberosRealm != want.KerberosRealm ||
		cfg.KerberosConfigFile != want.KerberosConfigFile || cfg.KerberosServiceName != want.KerberosServiceName {
		t.Fatalf("loadConfig mapped %+v", cfg)
	}

	u, _ := url.Parse("https://trino.example.com")
	tc := NewScaler(cfg).trinoConfig(&params{server: u, catalog: "c", schema: "s"}, "")
	if !tc.KerberosEnabled || tc.KerberosKeytabPath != want.KerberosKeytabFile || tc.KerberosPrincipal != want.KerberosPrincipal ||
		tc.KerberosRealm != want.KerberosRealm || tc.KerberosConfigPath != want.KerberosConfigFile || tc.KerberosRemoteServiceName != "trino-svc" {
		t.Fatalf("client config = %+v", tc)
	}
	if tc.AccessToken != "" || tc.OAuth2ClientID != "" || !strings.HasPrefix(tc.ServerURI, "https://keda@") {
		t.Errorf("client config has other credentials or no session user: %+v", tc)
	}
}

func TestOAuth2IsPassedToTheClient(t *testing.T) {
	o := newOAuthFixture(t, http.StatusOK)
	cfg, _, err := loadConfig(env(o.env))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(oauthTrinoURL)
	tc := NewScaler(cfg).trinoConfig(&params{server: u}, "")
	if tc.OAuth2ClientID != "keda-client" || tc.OAuth2ClientSecret != "idp-secret-value" || tc.OAuth2TokenEndpoint != oauthIdpURL || tc.OAuth2Scope != "trino.query" {
		t.Fatalf("client config = %+v", tc)
	}
}

func TestLoadConfigAuthTable(t *testing.T) {
	oauth := []string{"TRINO_OAUTH2_CLIENT_ID", "id-value", "TRINO_OAUTH2_CLIENT_SECRET", "sec-value", "TRINO_OAUTH2_TOKEN_ENDPOINT", "https://idp.example.com/token"}
	kerb := []string{"TRINO_KERBEROS_KEYTAB_FILE", "/k", "TRINO_KERBEROS_PRINCIPAL", "p", "TRINO_KERBEROS_REALM", "R", "TRINO_KERBEROS_CONFIG_FILE", "/c"}
	cat := func(parts ...[]string) map[string]string {
		var all []string
		for _, p := range parts {
			all = append(all, p...)
		}
		return envFor(all...)
	}
	pw := []string{"TRINO_PASSWORD", "pw-value"}
	tok := []string{"TRINO_ACCESS_TOKEN", "tok-value"}
	for name, tc := range map[string]struct {
		env  map[string]string
		want []string
	}{
		"oauth without secret":    {envFor(oauth[0], oauth[1], oauth[4], oauth[5]), []string{"TRINO_OAUTH2_CLIENT_SECRET"}},
		"oauth without id":        {envFor(oauth[2], oauth[3], oauth[4], oauth[5]), []string{"TRINO_OAUTH2_CLIENT_ID"}},
		"oauth without endpoint":  {envFor(oauth[0], oauth[1], oauth[2], oauth[3]), []string{"TRINO_OAUTH2_TOKEN_ENDPOINT"}},
		"oauth scope alone":       {envFor("TRINO_OAUTH2_SCOPE", "x"), []string{"TRINO_OAUTH2_CLIENT_ID"}},
		"oauth http endpoint":     {cat(oauth, []string{"TRINO_OAUTH2_TOKEN_ENDPOINT", "http://idp.example.com/token"}), []string{"TRINO_OAUTH2_TOKEN_ENDPOINT", "https"}},
		"kerberos without keytab": {envFor(kerb[2], kerb[3], kerb[4], kerb[5], kerb[6], kerb[7]), []string{"TRINO_KERBEROS_KEYTAB_FILE"}},
		"kerberos without princ":  {envFor(kerb[0], kerb[1], kerb[4], kerb[5], kerb[6], kerb[7]), []string{"TRINO_KERBEROS_PRINCIPAL"}},
		"kerberos without realm":  {envFor(kerb[0], kerb[1], kerb[2], kerb[3], kerb[6], kerb[7]), []string{"TRINO_KERBEROS_REALM"}},
		"kerberos without config": {envFor(kerb[0], kerb[1], kerb[2], kerb[3], kerb[4], kerb[5]), []string{"TRINO_KERBEROS_CONFIG_FILE"}},
		"kerberos service alone":  {envFor("TRINO_KERBEROS_SERVICE_NAME", "x"), []string{"TRINO_KERBEROS_KEYTAB_FILE"}},
		"password and oauth":      {cat(pw, oauth), []string{"TRINO_PASSWORD", "TRINO_OAUTH2_CLIENT_ID"}},
		"password and kerberos":   {cat(pw, kerb), []string{"TRINO_PASSWORD", "TRINO_KERBEROS_PRINCIPAL"}},
		"token and oauth":         {cat(tok, oauth), []string{"TRINO_ACCESS_TOKEN", "TRINO_OAUTH2_CLIENT_ID"}},
		"token and kerberos":      {cat(tok, kerb), []string{"TRINO_ACCESS_TOKEN", "TRINO_KERBEROS_PRINCIPAL"}},
		"oauth and kerberos":      {cat(oauth, kerb), []string{"TRINO_OAUTH2_CLIENT_ID", "TRINO_KERBEROS_PRINCIPAL"}},
		"token file and oauth":    {cat([]string{"TRINO_ACCESS_TOKEN_FILE", "/t"}, oauth), []string{"TRINO_ACCESS_TOKEN_FILE", "TRINO_OAUTH2_CLIENT_ID"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := loadConfig(env(tc.env))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
			for _, secret := range []string{"pw-value", "tok-value", "sec-value", "id-value"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error leaks %q: %v", secret, err)
				}
			}
		})
	}
	// Each method alone, and with the transport settings, is fine.
	for name, e := range map[string]map[string]string{"oauth": cat(oauth), "kerberos": cat(kerb), "password": cat(pw),
		"oauth and headers": cat(oauth, []string{"TRINO_EXTRA_HEADERS", "X-A: b"})} {
		if _, _, err := loadConfig(env(e)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOAuth2LogsNoSecret(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		o := newOAuthFixture(t, status)
		getMetric(t, o.scaler(t), meta(o.f, "serverAddress", oauthTrinoURL))
	}
	out := buf.String()
	if !strings.Contains(out, "trino query") {
		t.Fatalf("nothing was logged: %q", out)
	}
	if strings.Contains(out, "idp-secret-value") || strings.Contains(out, "issued-token") {
		t.Errorf("log leaks a secret: %s", out)
	}
}

// recordingRT records the requests that reach it, instead of the network.
type recordingRT struct {
	mu   sync.Mutex
	seen []*http.Request
}

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.seen = append(r.seen, req)
	r.mu.Unlock()
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}

func (r *recordingRT) count() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.seen) }

func roundTrip(t *testing.T, s *Scaler, method, target string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s.client.Transport.RoundTrip(req)
}

func TestTransportRefusesPlainHTTPWhenASecretIsConfigured(t *testing.T) {
	for name, cfg := range map[string]Config{
		"extra headers": {ExtraHeaders: http.Header{"X-Key": {"k-123"}}},
		"token":         {AccessToken: "t0k"},
		"client cert":   {ClientCertFile: "/c"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := &recordingRT{}
			cfg.Username, cfg.AllowedHosts, cfg.HTTPClient = "keda", []string{"trino.example.com"}, &http.Client{Transport: rt}
			s := NewScaler(cfg)
			_, err := roundTrip(t, s, "GET", "http://trino.example.com/x")
			if err == nil || !strings.Contains(err.Error(), "http") || !strings.Contains(err.Error(), "trino.example.com") {
				t.Fatalf("err = %v", err)
			}
			if strings.Contains(err.Error(), "k-123") || strings.Contains(err.Error(), "t0k") {
				t.Fatalf("a secret is in the error: %v", err)
			}
			if rt.count() != 0 {
				t.Fatal("a plain HTTP request was sent")
			}
			if _, err := roundTrip(t, s, "GET", "https://trino.example.com/x"); err != nil {
				t.Fatalf("https: %v", err)
			}
		})
	}
	rt := &recordingRT{}
	s := NewScaler(Config{Username: "keda", AllowedHosts: []string{"trino.example.com"}, HTTPClient: &http.Client{Transport: rt}})
	if _, err := roundTrip(t, s, "GET", "http://trino.example.com/x"); err != nil || rt.count() != 1 {
		t.Fatalf("plain HTTP without any secret: %v, %d requests", err, rt.count())
	}
}

func TestTokenEndpointRequestRules(t *testing.T) {
	rt := &recordingRT{}
	s := NewScaler(Config{
		Username: "keda", AllowedHosts: []string{"trino.example.com"}, HTTPClient: &http.Client{Transport: rt},
		OAuth2ClientID: "c", OAuth2ClientSecret: "s", OAuth2TokenEndpoint: oauthIdpURL,
		ExtraHeaders: http.Header{"X-Key": {"k-123"}},
	})
	for _, tc := range []struct{ method, url string }{
		{"POST", "https://idp.example.com/other"},
		{"GET", oauthIdpURL},
		{"POST", "http://idp.example.com/oauth/token"},
	} {
		if _, err := roundTrip(t, s, tc.method, tc.url); err == nil {
			t.Errorf("%s %s was let through", tc.method, tc.url)
		}
	}
	if rt.count() != 0 {
		t.Fatalf("%d refused requests were sent", rt.count())
	}
	if _, err := roundTrip(t, s, "POST", oauthIdpURL); err != nil || rt.count() != 1 {
		t.Fatalf("token request: %v, %d sent", err, rt.count())
	}
	if rt.seen[0].Header.Get("X-Key") != "" {
		t.Error("extra headers were sent to the token endpoint")
	}
	if _, err := roundTrip(t, s, "GET", "https://trino.example.com/x"); err != nil || rt.seen[1].Header.Get("X-Key") != "k-123" {
		t.Errorf("extra headers missing on a Trino request: %v", err)
	}
}

func TestWhitespaceOnlyVariablesAreUnset(t *testing.T) {
	cfg, _, err := loadConfig(env(envFor("TRINO_ACCESS_TOKEN", "  \n", "TRINO_PASSWORD", "pw-value", "TRINO_EXTRA_HEADERS", " \n ",
		"TRINO_OAUTH2_CLIENT_SECRET", " ")))
	if err != nil {
		t.Fatalf("whitespace-only variables must count as unset: %v", err)
	}
	if cfg.AccessToken != "" || len(cfg.ExtraHeaders) != 0 || cfg.Password != "pw-value" || cfg.OAuth2ClientSecret != "" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestClientCertificateIsCheckedAtStartup(t *testing.T) {
	ca := newPKI(t)
	certPEM, keyPEM := ca.issue(t, x509.ExtKeyUsageClientAuth)
	other, otherKey := ca.issue(t, x509.ExtKeyUsageClientAuth)
	_ = other
	good := writeFile(t, "tls.crt", certPEM)
	for name, e := range map[string]map[string]string{
		"missing file": envFor("TRINO_CLIENT_CERT_FILE", filepath.Join(t.TempDir(), "none"), "TRINO_CLIENT_KEY_FILE", writeFile(t, "k", keyPEM)),
		"mismatch":     envFor("TRINO_CLIENT_CERT_FILE", good, "TRINO_CLIENT_KEY_FILE", writeFile(t, "k2", otherKey)),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := loadConfig(env(e))
			if err == nil || !strings.Contains(err.Error(), "TRINO_CLIENT_CERT_FILE") || !strings.Contains(err.Error(), "TRINO_CLIENT_KEY_FILE") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestAccessTokenFileTooLarge(t *testing.T) {
	f := fakeTrino(t, true, value("bigint", 1))
	path := writeFile(t, "big", bytes.Repeat([]byte("a"), 1<<20+1))
	_, err := getMetric(t, scalerTrusting(t, f, envFor("TRINO_ACCESS_TOKEN_FILE", path)), meta(f))
	wantCode(t, err, codes.Unavailable)
	if !strings.Contains(err.Error(), path) || f.queries() != 0 {
		t.Fatalf("err = %v, queries = %d", err, f.queries())
	}
}

func TestOAuth2TokenIsReusedAcrossQueries(t *testing.T) {
	o := newOAuthFixture(t, http.StatusOK)
	s := o.scaler(t)
	for _, q := range []string{"SELECT 1", "SELECT 2", "SELECT 3"} {
		if _, err := getMetric(t, s, meta(o.f, "serverAddress", oauthTrinoURL, "query", q)); err != nil {
			t.Fatal(err)
		}
	}
	if o.f.queries() != 3 {
		t.Fatalf("queries = %d", o.f.queries())
	}
	if n := o.idpHits(); n != 1 {
		t.Fatalf("token requests = %d, want 1", n)
	}
}

func TestOAuth2TokenIsRenewedOnceWhenRejected(t *testing.T) {
	o := newOAuthFixture(t, http.StatusOK)
	s := o.scaler(t)
	if _, err := getMetric(t, s, meta(o.f, "serverAddress", oauthTrinoURL)); err != nil {
		t.Fatal(err)
	}
	o.revoke("issued-token")
	got, err := getMetric(t, s, meta(o.f, "serverAddress", oauthTrinoURL, "query", "SELECT 2"))
	if err != nil || got != 5 {
		t.Fatalf("after revocation: %v, %v", got, err)
	}
	if n := o.idpHits(); n != 2 {
		t.Fatalf("token requests = %d, want 2", n)
	}
	s.Close()
	if len(s.dbs) != 0 {
		t.Fatal("Close left connections open")
	}
}
