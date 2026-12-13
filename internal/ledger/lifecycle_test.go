package ledger

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestExpiryAndDatabaseFailure(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(1, 5))
	p := reserve(t, s, "a0", "first", testutil.Quote(5))
	fail := signFunc(func(context.Context, x402.Authorization) (string, error) { return "", errors.New("disconnected") })
	if _, _, err := s.Sign(t.Context(), "a0", p.ID, fail); err == nil {
		t.Fatal("expected signer failure")
	}
	for _, mode := range []string{"pending", "used", "expired"} {
		got, err := s.Reconcile(t.Context(), "a0", p.ID, "", testutil.MockChain(t, p.ValidAfter, p.ValidBefore, p.Amount, p.Nonce, mode))
		want := "unknown"
		if mode == "expired" {
			want = "expired"
		}
		if err != nil || got.State != want {
			t.Fatal(mode, got, err)
		}
	}
	next := reserve(t, s, "a0", "next", testutil.Quote(5))
	if next.State != "reserved" {
		t.Fatal(next)
	}
	db.Close()
	var called bool
	never := signFunc(func(context.Context, x402.Authorization) (string, error) { called = true; return "", nil })
	if _, _, err := s.Sign(t.Context(), "a0", next.ID, never); err == nil || called {
		t.Fatal("signer called without committed database state")
	}
}

func TestCrashDuringSignerCall(t *testing.T) {
	if childDSN := os.Getenv("GRUMP_CRASH_TEST_DSN"); childDSN != "" {
		db, err := sql.Open("postgres", childDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := open(t, db, policy(1, 5))
		signer := x402.RemoteSigner{URL: os.Getenv("GRUMP_CRASH_SIGNER")}
		if _, _, err := s.Sign(t.Context(), "a0", os.Getenv("GRUMP_CRASH_ID"), signer); err != nil {
			t.Fatal(err)
		}
		return
	}
	db := testutil.DB(t)
	s := open(t, db, policy(1, 5))
	p := reserve(t, s, "a0", "crash", testutil.Quote(5))
	var schema string
	if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	childDSN, err := url.Parse(os.Getenv("GRUMP_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	q := childDSN.Query()
	q.Set("search_path", schema)
	childDSN.RawQuery = q.Encode()
	entered, release := make(chan struct{}), make(chan struct{})
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(504)
	}))
	defer signer.Close()
	defer close(release)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestCrashDuringSignerCall$")
	cmd.Env = append(os.Environ(), "GRUMP_CRASH_TEST_DSN="+childDSN.String(), "GRUMP_CRASH_ID="+p.ID, "GRUMP_CRASH_SIGNER="+signer.URL)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	select {
	case <-entered:
	case <-time.After(12 * time.Second):
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("child did not reach signer: %s", output.String())
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected process termination")
	}
	restarted := open(t, db, policy(1, 5))
	got, err := restarted.Get(t.Context(), "a0", p.ID)
	if err != nil || got.State != "unknown" || got.Reason != "signing_unconfirmed" {
		t.Fatal(got, err)
	}
	if got := reserve(t, restarted, "a0", "after-crash", testutil.Quote(1)); got.Reason != "budget_exceeded" {
		t.Fatal(got)
	}
}

func TestReconcilerFindsFinalizedTransfer(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(1, 5))
	p := reserve(t, s, "a0", "worker", testutil.Quote(5))
	if err := s.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE grump_payment SET state='unknown',valid_after=1000,valid_before=1006 WHERE id=$1", p.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	blockHash := "0x" + strings.Repeat("a", 64)
	txHash := "0x" + strings.Repeat("b", 64)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0x2105"
		case "eth_getBlockByNumber":
			n := uint64(512)
			if string(req.Params[0]) != `"finalized"` {
				var raw string
				json.Unmarshal(req.Params[0], &raw)
				n, _ = strconv.ParseUint(strings.TrimPrefix(raw, "0x"), 16, 64)
			}
			result = map[string]string{"number": fmt.Sprintf("0x%x", n), "hash": blockHash, "timestamp": fmt.Sprintf("0x%x", n*2)}
		case "eth_call":
			result = "0x" + strings.Repeat("0", 63) + "1"
		case "eth_getLogs":
			var filter struct {
				FromBlock, ToBlock string
				Topics             []string
			}
			if err := json.Unmarshal(req.Params[0], &filter); err != nil || filter.FromBlock != "0x1f5" || filter.ToBlock != "0x1f6" ||
				len(filter.Topics) != 3 || filter.Topics[2] != p.Nonce {
				t.Errorf("bad filter %+v %v", filter, err)
			}
			result = []map[string]string{{"transactionHash": txHash}}
		case "eth_getTransactionReceipt":
			result = map[string]any{"status": "0x1", "blockNumber": "0x1f5", "blockHash": blockHash, "transactionHash": txHash, "logs": testutil.TransferLogs(p.Nonce, p.Amount)}
		default:
			t.Error(req.Method)
		}
		json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	defer endpoint.Close()
	if worked, err := s.reconcileNext(t.Context(), x402.RPC{URL: endpoint.URL}); err != nil || !worked {
		t.Fatal(worked, err)
	}
	got, err := s.Get(t.Context(), "a0", p.ID)
	if err != nil || got.State != "settled" || got.TxHash != txHash {
		t.Fatal(got, err)
	}
}
