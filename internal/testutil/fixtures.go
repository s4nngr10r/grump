package testutil

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	_ "github.com/lib/pq"
	"golang.org/x/crypto/sha3"

	"grump/internal/x402"
)

const Recipient = "0x2222222222222222222222222222222222222222"

const Payer = "0x7e5f4552091a69125d5dfcb7b8c2659029395bdf"

func Quote(amount int64) x402.Intent {
	return x402.Intent{Resource: "https://seller.example/data", Requirement: x402.Requirement{
		Scheme: "exact", Network: x402.Network, Amount: strconv.FormatInt(amount, 10), Asset: x402.Asset, PayTo: Recipient,
		MaxTimeoutSeconds: 60, Extra: x402.Extra{Name: "USD Coin", Version: "2"},
	}}
}

func Challenge(i x402.Intent) string {
	raw, _ := json.Marshal(map[string]any{"x402Version": 2, "resource": map[string]string{"url": i.Resource}, "accepts": []x402.Requirement{i.Requirement}})
	return base64.StdEncoding.EncodeToString(raw)
}

func DB(t testing.TB) *sql.DB {
	t.Helper()
	dsn := os.Getenv("GRUMP_TEST_DSN")
	if dsn == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("GRUMP_TEST_DSN is required in GitHub Actions")
		}
		t.Skip("GRUMP_TEST_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "grump_test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec("CREATE SCHEMA " + name); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	params := u.Query()
	params.Set("search_path", name)
	u.RawQuery = params.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(12)
	t.Cleanup(func() {
		db.Close()
		if _, err := admin.Exec("DROP SCHEMA " + name + " CASCADE"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	return db
}

func Signature(a x402.Authorization) string {
	// Public test vector key. Never use it for real funds.
	signer, _, err := x402.LocalSigner(DevKey)
	if err != nil {
		panic(err)
	}
	sig, err := signer.Sign(context.Background(), a)
	if err != nil {
		panic(err)
	}
	return sig
}

func MockChain(t *testing.T, validAfter, validBefore, amount int64, nonce string, mode string) x402.RPC {
	t.Helper()
	hash := "0x" + strings.Repeat("a", 64)
	txHash := "0x" + strings.Repeat("b", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		var out any
		switch req.Method {
		case "eth_chainId":
			out = "0x2105"
		case "eth_getBlockByNumber":
			stamp := validBefore + 1
			if mode == "settle" {
				stamp = validAfter + 1
			}
			if mode == "pending" {
				stamp = validBefore - 1
			}
			out = map[string]string{"number": "0xff", "hash": hash, "timestamp": fmt.Sprintf("0x%x", stamp)}
		case "eth_getTransactionReceipt":
			if mode == "settle" {
				out = map[string]any{"status": "0x1", "blockNumber": "0xff", "blockHash": hash, "transactionHash": txHash, "logs": TransferLogs(nonce, amount)}
			}
		case "eth_call":
			if len(req.Params) != 2 || !strings.Contains(string(req.Params[1]), hash) {
				t.Error("expiry check must be anchored to the finalized block")
			}
			out = "0x" + strings.Repeat("0", 64)
			if mode == "used" {
				out = "0x" + strings.Repeat("0", 63) + "1"
			}
		default:
			t.Error(req.Method)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": out})
	}))
	t.Cleanup(srv.Close)
	return x402.RPC{URL: srv.URL}
}

const DevKey = "0000000000000000000000000000000000000000000000000000000000000001"

func TransferLogs(nonce string, amount int64) []any {
	topic := func(event string) string {
		h := sha3.NewLegacyKeccak256()
		h.Write([]byte(event))
		return "0x" + hex.EncodeToString(h.Sum(nil))
	}
	from, to := "0x"+strings.Repeat("0", 24)+Payer[2:], "0x"+strings.Repeat("0", 24)+Recipient[2:]
	return []any{
		map[string]any{"address": x402.Asset, "topics": []string{topic("AuthorizationUsed(address,bytes32)"), from, nonce}},
		map[string]any{"address": x402.Asset, "topics": []string{topic("Transfer(address,address,uint256)"), from, to}, "data": fmt.Sprintf("0x%064x", amount)},
	}
}
