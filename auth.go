package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// needsHTTPS reports whether a secret travels with the requests: a trigger
// that names an http:// server is then rejected.
func (c Config) needsHTTPS() bool {
	return c.Password != "" || c.AccessToken != "" || c.AccessTokenFile != "" ||
		c.OAuth2ClientID != "" || c.KerberosPrincipal != "" || c.ClientCertFile != "" || len(c.ExtraHeaders) > 0
}

// token returns the access token to send, or "" for none. A token file is read
// again on every call, so a rotated token needs no restart. Errors name the
// file, never its content.
func (c Config) token() (string, error) {
	if c.AccessTokenFile == "" {
		return c.AccessToken, nil
	}
	b, err := readLimited(c.AccessTokenFile)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return "", fmt.Errorf("cannot read access token file %s: %w", c.AccessTokenFile, err)
	}
	if len(b) > maxTokenFile {
		return "", fmt.Errorf("access token file %s is larger than 1 MiB", c.AccessTokenFile)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("access token file %s is empty", c.AccessTokenFile)
	}
	return t, nil
}

const maxTokenFile = 1 << 20

// readLimited reads at most maxTokenFile+1 bytes, so the caller can tell "too large".
func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxTokenFile+1))
}

// validHeaderName is an HTTP token (RFC 9110).
func validHeaderName(n string) bool {
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return n != ""
}

// parseExtraHeaders reads lines of "Name: value". Errors name the header or the
// line number, never a value.
func parseExtraHeaders(raw string) (http.Header, error) {
	h := http.Header{}
	for i, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("TRINO_EXTRA_HEADERS line %d is not of the form \"Name: value\"", i+1)
		}
		if !validHeaderName(name) {
			return nil, fmt.Errorf("TRINO_EXTRA_HEADERS: header %q has an invalid name", name)
		}
		if l := strings.ToLower(name); l == "host" || l == "authorization" || strings.HasPrefix(l, "x-trino-") {
			return nil, fmt.Errorf("TRINO_EXTRA_HEADERS: header %q is not allowed", name)
		}
		value = strings.TrimSpace(value)
		if strings.ContainsFunc(value, func(c rune) bool { return c < 0x20 && c != '\t' || c == 0x7f }) {
			return nil, fmt.Errorf("TRINO_EXTRA_HEADERS: header %q has a control character in its value", name)
		}
		h.Add(name, value)
	}
	return h, nil
}

// newHTTPClient builds the client for the TLS settings, or returns nil when
// there are none, which leaves Go's default transport. The CA is added to the
// system roots; the client certificate is loaded on every handshake, so a
// renewed one needs no restart.
func newHTTPClient(caFile, certFile, keyFile string) (*http.Client, error) {
	if caFile == "" && certFile == "" {
		return nil, nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("TRINO_CA_FILE: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("TRINO_CA_FILE: loading the system roots: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("TRINO_CA_FILE: %s has no valid PEM certificate", caFile)
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	if certFile != "" {
		if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
			return nil, fmt.Errorf("TRINO_CLIENT_CERT_FILE %s and TRINO_CLIENT_KEY_FILE %s: %w", certFile, keyFile, err)
		}
		tr.TLSClientConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c, err := tls.LoadX509KeyPair(certFile, keyFile)
			return &c, err
		}
	}
	return &http.Client{Transport: tr}, nil
}

// setVars returns the names whose variable is set.
func setVars(getenv func(string) string, names ...string) []string {
	var set []string
	for _, n := range names {
		if getenv(n) != "" {
			set = append(set, n)
		}
	}
	return set
}

// checkAuthVars rejects combinations of the authentication variables. At most
// one method may be set; a client certificate needs its key.
func checkAuthVars(getenv func(string) string) error {
	if len(setVars(getenv, "TRINO_ACCESS_TOKEN", "TRINO_ACCESS_TOKEN_FILE")) == 2 {
		return errors.New("TRINO_ACCESS_TOKEN and TRINO_ACCESS_TOKEN_FILE cannot both be set")
	}
	var used []string
	methods := 0
	for _, method := range [][]string{
		{"TRINO_PASSWORD"},
		{"TRINO_ACCESS_TOKEN", "TRINO_ACCESS_TOKEN_FILE"},
		oauth2Vars,
		kerberosVars,
	} {
		if set := setVars(getenv, method...); len(set) > 0 {
			used = append(used, set...)
			methods++
		}
	}
	if methods > 1 {
		return fmt.Errorf("%s cannot be combined: use at most one of a password, an access token, OAuth2 client credentials or Kerberos", strings.Join(used, ", "))
	}
	if len(setVars(getenv, "TRINO_CLIENT_CERT_FILE", "TRINO_CLIENT_KEY_FILE")) == 1 {
		return errors.New("TRINO_CLIENT_CERT_FILE and TRINO_CLIENT_KEY_FILE must be set together")
	}
	if err := requireAll(getenv, oauth2Vars, "TRINO_OAUTH2_CLIENT_ID", "TRINO_OAUTH2_CLIENT_SECRET", "TRINO_OAUTH2_TOKEN_ENDPOINT"); err != nil {
		return err
	}
	if err := requireAll(getenv, kerberosVars, "TRINO_KERBEROS_KEYTAB_FILE", "TRINO_KERBEROS_PRINCIPAL", "TRINO_KERBEROS_REALM", "TRINO_KERBEROS_CONFIG_FILE"); err != nil {
		return err
	}
	if ep := getenv("TRINO_OAUTH2_TOKEN_ENDPOINT"); ep != "" {
		if u, err := url.Parse(ep); err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return errors.New("TRINO_OAUTH2_TOKEN_ENDPOINT must be an https:// URL")
		}
	}
	return nil
}

var (
	oauth2Vars   = []string{"TRINO_OAUTH2_CLIENT_ID", "TRINO_OAUTH2_CLIENT_SECRET", "TRINO_OAUTH2_TOKEN_ENDPOINT", "TRINO_OAUTH2_SCOPE"}
	kerberosVars = []string{"TRINO_KERBEROS_KEYTAB_FILE", "TRINO_KERBEROS_PRINCIPAL", "TRINO_KERBEROS_REALM", "TRINO_KERBEROS_CONFIG_FILE", "TRINO_KERBEROS_SERVICE_NAME"}
)

// requireAll fails when some variable of group is set but one of required is not.
func requireAll(getenv func(string) string, group []string, required ...string) error {
	if len(setVars(getenv, group...)) == 0 {
		return nil
	}
	var missing []string
	for _, n := range required {
		if getenv(n) == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s must be set together; missing %s", strings.Join(required, ", "), strings.Join(missing, ", "))
	}
	return nil
}
