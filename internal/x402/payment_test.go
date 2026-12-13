package x402_test

import (
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestChallengeAndSignature(t *testing.T) {
	i := testutil.Quote(100)
	if _, err := x402.DecodeChallenge(testutil.Challenge(i), 0); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*x402.Intent){
		func(i *x402.Intent) { i.Requirement.Network = "eip155:84532" },
		func(i *x402.Intent) { i.Requirement.Asset = testutil.Payer },
		func(i *x402.Intent) { i.Requirement.Extra.Name = "USDC" },
		func(i *x402.Intent) { i.Requirement.Extra.Transfer = "permit2" },
		func(i *x402.Intent) { i.Requirement.Amount = "1.2" },
		func(i *x402.Intent) { i.Requirement.MaxTimeoutSeconds = 301 },
		func(i *x402.Intent) { i.Resource = "http://seller.example" },
	} {
		mutated := i
		mutate(&mutated)
		if _, err := x402.DecodeChallenge(testutil.Challenge(mutated), 0); !errors.Is(err, x402.ErrInput) {
			t.Fatal(mutated, err)
		}
	}
	a := x402.Authorization{From: testutil.Payer, To: testutil.Recipient, Value: "100", ValidAfter: "1", ValidBefore: "2", Nonce: "0x" + strings.Repeat("1", 64)}
	sig := testutil.Signature(a)
	if !a.Verify(sig) {
		t.Fatal("valid signature rejected")
	}
	a.Value = "101"
	if a.Verify(sig) {
		t.Fatal("altered amount accepted")
	}
}

func TestReferenceSigner(t *testing.T) {
	local, from, err := x402.LocalSigner(testutil.DevKey)
	if err != nil || from != testutil.Payer {
		t.Fatal(from, err)
	}
	key := "test-signer-credential"
	h, err := x402.SignerHandler(from, key, local)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	now := time.Now().Unix()
	a := x402.Authorization{From: from, To: testutil.Recipient, Value: "100", ValidAfter: strconv.FormatInt(now-1, 10), ValidBefore: strconv.FormatInt(now+60, 10), Nonce: "0x" + strings.Repeat("a", 64)}
	sig, err := (x402.RemoteSigner{URL: server.URL + "/sign", Token: key}).Sign(t.Context(), a)
	if err != nil || !a.Verify(sig) {
		t.Fatal(err)
	}
	a.From = testutil.Recipient
	if _, err := (x402.RemoteSigner{URL: server.URL + "/sign", Token: key}).Sign(t.Context(), a); err == nil {
		t.Fatal("unexpected payer accepted")
	}
}
