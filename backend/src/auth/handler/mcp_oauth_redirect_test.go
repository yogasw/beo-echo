package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func TestValidateRedirectURI(t *testing.T) {
	ok := []string{
		"https://client.example.com/callback",
		"https://client.example.com/api/mcp/auth_callback?x=1",
		"http://localhost:33418/callback",
		"http://127.0.0.1:8080/cb",
		"http://[::1]:9000/cb",
	}
	for _, u := range ok {
		if err := validateRedirectURI(u); err != nil {
			t.Errorf("expected %q to be allowed, got %v", u, err)
		}
	}

	bad := []string{
		"javascript:alert(document.domain)",
		"JavaScript://example.com/%0Aalert(1)",
		"data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)",
		"http://evil.example.com/cb",
		"https://user:pass@client.example.com/cb",
		"https://client.example.com/cb#frag",
		"//client.example.com/cb",
		"/relative/cb",
		"",
	}
	for _, u := range bad {
		if err := validateRedirectURI(u); err == nil {
			t.Errorf("expected %q to be rejected", u)
		}
	}
}

func TestVerifyPKCERequiresS256(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	if !verifyPKCE(challenge, "S256", verifier) {
		t.Fatal("valid S256 verifier rejected")
	}
	if verifyPKCE(challenge, "S256", "wrong") {
		t.Fatal("wrong verifier accepted")
	}
	if verifyPKCE(verifier, "plain", verifier) {
		t.Fatal("plain PKCE must be rejected")
	}
	if verifyPKCE(challenge, "S256", "") {
		t.Fatal("empty verifier accepted")
	}
}
