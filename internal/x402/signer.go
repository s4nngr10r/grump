package x402

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"

	"grump/internal/credential"
)

type Local func(context.Context, Authorization) (string, error)

func (s Local) Sign(ctx context.Context, a Authorization) (string, error) {
	return s(ctx, a)
}

func LocalSigner(keyHex string) (Local, string, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(keyHex, "0x"))
	var scalar secp256k1.ModNScalar
	if err != nil || len(raw) != 32 || scalar.SetByteSlice(raw) || scalar.IsZero() {
		return nil, "", ErrInput
	}
	key := secp256k1.NewPrivateKey(&scalar)
	payer := "0x" + keccak(string(key.PubKey().SerializeUncompressed()[1:]))[24:]
	return func(_ context.Context, a Authorization) (string, error) {
		sig := ecdsa.SignCompact(key, a.digest(), false)
		return "0x" + hex.EncodeToString(append(sig[1:], sig[0])), nil
	}, payer, nil
}

func SignerHandler(payer, key string, sign Local) (http.Handler, error) {
	if !ValidAddress(payer) || !credential.Private(key) || sign == nil {
		return nil, ErrInput
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sign", func(w http.ResponseWriter, r *http.Request) {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(provided), []byte(key)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		var request struct {
			PrimaryType string `json:"primaryType"`
			Domain      struct {
				Name              string `json:"name"`
				Version           string `json:"version"`
				ChainID           int    `json:"chainId"`
				VerifyingContract string `json:"verifyingContract"`
			} `json:"domain"`
			Message Authorization `json:"message"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_input"})
			return
		}
		a := request.Message
		amount, e1 := strconv.ParseInt(a.Value, 10, 64)
		after, e2 := strconv.ParseInt(a.ValidAfter, 10, 64)
		before, e3 := strconv.ParseInt(a.ValidBefore, 10, 64)
		now := time.Now().Unix()
		d := request.Domain
		if request.PrimaryType != "TransferWithAuthorization" || d.Name != "USD Coin" || d.Version != "2" || d.ChainID != 8453 ||
			!strings.EqualFold(d.VerifyingContract, Asset) || !strings.EqualFold(a.From, payer) ||
			!ValidAddress(a.To) || !hashPattern.MatchString(a.Nonce) || e1 != nil || e2 != nil || e3 != nil ||
			amount <= 0 || after < 0 || after > now+5 || before <= now || before > after+301 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_input"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		sig, err := sign.Sign(ctx, a)
		if err != nil || !a.Verify(sig) {
			log.Print("signer unavailable")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "operation_failed"})
			return
		}
		writeJSON(w, 200, map[string]string{"signature": sig})
	})
	return mux, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type RemoteSigner struct {
	URL   string
	Token string
}

func (s RemoteSigner) Sign(ctx context.Context, a Authorization) (string, error) {
	var response struct {
		Signature string `json:"signature"`
	}
	err := post(ctx, s.URL, s.Token, map[string]any{
		"primaryType": "TransferWithAuthorization",
		"domain":      map[string]any{"name": "USD Coin", "version": "2", "chainId": 8453, "verifyingContract": Asset},
		"message":     a,
	}, &response)
	return response.Signature, err
}
