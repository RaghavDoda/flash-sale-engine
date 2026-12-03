package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestIssueAndVerify(t *testing.T) {
	iss := NewIssuer("s3cret", time.Hour)
	tok, err := iss.IssueGuest()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.UserID, "guest-") {
		t.Fatalf("unexpected user id %q", tok.UserID)
	}
	sub, err := iss.Verify(tok.Token)
	if err != nil || sub != tok.UserID {
		t.Fatalf("verify: %v %q", err, sub)
	}
}

func TestRejects(t *testing.T) {
	iss := NewIssuer("s3cret", time.Hour)
	other := NewIssuer("other", time.Hour)
	tok, _ := other.Issue("u1")
	if _, err := iss.Verify(tok.Token); err == nil {
		t.Fatal("accepted token with wrong secret")
	}
	expired := NewIssuer("s3cret", -time.Minute)
	tok, _ = expired.Issue("u1")
	if _, err := iss.Verify(tok.Token); err == nil {
		t.Fatal("accepted expired token")
	}
	none := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"sub": "u1", "exp": time.Now().Add(time.Hour).Unix()})
	s, _ := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if _, err := iss.Verify(s); err == nil {
		t.Fatal("accepted alg=none")
	}
	if _, err := iss.Verify("garbage"); err == nil {
		t.Fatal("accepted garbage")
	}
}
