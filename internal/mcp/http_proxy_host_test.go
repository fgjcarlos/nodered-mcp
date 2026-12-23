package mcp

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
	"github.com/fgjcarlos/nodered-mcp/internal/oauth"
)

// TestRunHTTP_ForeignHostOnLoopback pins issue #508. A reverse proxy on the
// same machine connects over loopback and may keep the public Host header.
// With a token or OAuth the credential decides, whatever the Host says.
// Without either, a foreign Host is what a DNS rebinding attack looks like,
// so it must stay rejected.
func TestRunHTTP_ForeignHostOnLoopback(t *testing.T) {
	const foreign = "mcp.example.com"
	verifier, jwtToken := testOAuth(t)

	tests := []struct {
		name          string
		token         string
		verifier      *oauth.Verifier
		allowInsecure bool
		host          string // empty keeps the loopback address
		bearer        string // empty sends no Authorization header
		want          int
	}{
		{name: "token, foreign host", token: "s3cret", host: foreign, bearer: "s3cret", want: http.StatusOK},
		{name: "token, loopback host", token: "s3cret", bearer: "s3cret", want: http.StatusOK},
		{name: "token, foreign host, wrong token", token: "s3cret", host: foreign, bearer: "nope", want: http.StatusUnauthorized},
		{name: "token, foreign host, no credentials", token: "s3cret", host: foreign, want: http.StatusUnauthorized},
		{name: "oauth, foreign host", verifier: verifier, host: foreign, bearer: jwtToken, want: http.StatusOK},
		{name: "oauth, foreign host, invalid token", verifier: verifier, host: foreign, bearer: "nope", want: http.StatusUnauthorized},
		{name: "no auth, loopback host", want: http.StatusOK},
		{name: "no auth, foreign host", host: foreign, want: http.StatusForbidden},
		{name: "no auth, foreign host, unused token", host: foreign, bearer: "s3cret", want: http.StatusForbidden},
		{name: "no auth acknowledged, foreign host", allowInsecure: true, host: foreign, want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := nodered.NewClient(nodered.Options{SkipVersionProbe: true, BaseURL: "http://127.0.0.1:1"})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			srv := New(c, Options{Version: "test", AllowInsecureLoopback: tt.allowInsecure})
			addr, stop := runHTTPSmokeAuth(t, srv, tt.token, tt.verifier)
			defer stop()

			code, body := postInitialize(t, addr, tt.host, tt.bearer)
			if code != tt.want {
				t.Fatalf("status = %d, want %d (body %q)", code, tt.want, body)
			}
		})
	}
}

// postInitialize sends an MCP initialize request with the given Host header
// and bearer token, and returns the status and body.
func postInitialize(t *testing.T, addr, host, bearer string) (int, string) {
	t.Helper()
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{` +
		`"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/mcp", strings.NewReader(initialize))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Host = host
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// testOAuth returns a verifier backed by a local JWKS endpoint, and a JWT
// that it accepts.
func testOAuth(t *testing.T) (*oauth.Verifier, string) {
	t.Helper()
	const issuer, audience, kid = "https://idp.example", "nodered-mcp", "test-kid"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		enc := base64.RawURLEncoding
		fmt.Fprintf(w, `{"keys":[{"kty":"RSA","kid":%q,"alg":"RS256","use":"sig","n":%q,"e":%q}]}`,
			kid, enc.EncodeToString(key.N.Bytes()), enc.EncodeToString(big.NewInt(int64(key.E)).Bytes()))
	}))
	t.Cleanup(jwks.Close)

	verifier, err := oauth.NewVerifier(issuer, audience, oauth.NewKeyset(jwks.URL, time.Minute))
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": issuer, "aud": audience, "sub": "test",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return verifier, signed
}
