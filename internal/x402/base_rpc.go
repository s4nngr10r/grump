package x402

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/sha3"
)

type RPC struct{ URL string }

func (r RPC) call(ctx context.Context, method string, args []any, target any) error {
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := post(ctx, r.URL, "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": args}, &response); err != nil {
		return err
	}
	if len(response.Error) > 0 && string(response.Error) != "null" || len(response.Result) == 0 {
		return errors.New("Base RPC returned an error")
	}
	return json.Unmarshal(response.Result, target)
}

func keccak(s string) string {
	h := sha3.NewLegacyKeccak256()
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

func wordAddress(s string) string { return "0x" + strings.Repeat("0", 24) + strings.ToLower(s[2:]) }

type block struct {
	Number    string `json:"number"`
	Hash      string `json:"hash"`
	Timestamp string `json:"timestamp"`
}
type receipt struct {
	TransactionHash string `json:"transactionHash"`
	BlockHash       string `json:"blockHash"`
	BlockNumber     string `json:"blockNumber"`
	Status          string `json:"status"`
	Logs            []struct {
		Address string   `json:"address"`
		Topics  []string `json:"topics"`
		Data    string   `json:"data"`
	} `json:"logs"`
}

func (r receipt) matches(a Authorization) bool {
	amount, err := strconv.ParseInt(a.Value, 10, 64)
	if err != nil {
		return false
	}
	usedTopic := "0x" + keccak("AuthorizationUsed(address,bytes32)")
	transferTopic := "0x" + keccak("Transfer(address,address,uint256)")
	from, to := wordAddress(a.From), wordAddress(a.To)
	for i, l := range r.Logs {
		if i+1 >= len(r.Logs) || !strings.EqualFold(l.Address, Asset) || len(l.Topics) != 3 ||
			l.Topics[0] != usedTopic || l.Topics[1] != from || l.Topics[2] != a.Nonce {
			continue
		}
		transfer := r.Logs[i+1]
		if strings.EqualFold(transfer.Address, Asset) && len(transfer.Topics) == 3 &&
			transfer.Topics[0] == transferTopic && transfer.Topics[1] == from && transfer.Topics[2] == to &&
			transfer.Data == fmt.Sprintf("0x%064x", amount) {
			return true
		}
	}
	return false
}

func quantity(s string) (uint64, error) {
	if !strings.HasPrefix(s, "0x") {
		return 0, ErrInput
	}
	return strconv.ParseUint(s[2:], 16, 64)
}

type Evidence struct {
	State     string
	Reason    string
	SettledAt int64
}

func (r RPC) Outcome(ctx context.Context, a Authorization, txHash string) (Evidence, error) {
	validBefore, err := strconv.ParseUint(a.ValidBefore, 10, 64)
	if err != nil {
		return Evidence{}, ErrInput
	}
	var chain string
	if err := r.call(ctx, "eth_chainId", []any{}, &chain); err != nil {
		return Evidence{}, err
	}
	if chain != "0x2105" {
		return Evidence{}, errors.New("RPC is not Base mainnet")
	}
	var head block
	if err := r.call(ctx, "eth_getBlockByNumber", []any{"finalized", false}, &head); err != nil {
		return Evidence{}, err
	}
	height, err := quantity(head.Number)
	if err != nil || !hashPattern.MatchString(head.Hash) {
		return Evidence{}, errors.New("invalid finalized block")
	}
	timestamp, err := quantity(head.Timestamp)
	if err != nil {
		return Evidence{}, err
	}
	if txHash != "" {
		var rec receipt
		if err := r.call(ctx, "eth_getTransactionReceipt", []any{txHash}, &rec); err != nil {
			return Evidence{}, err
		}
		number, err := quantity(rec.BlockNumber)
		if err == nil && number <= height && rec.Status == "0x1" &&
			strings.EqualFold(rec.TransactionHash, txHash) && hashPattern.MatchString(rec.BlockHash) && rec.matches(a) {
			var canonical block
			if err := r.call(ctx, "eth_getBlockByNumber", []any{rec.BlockNumber, false}, &canonical); err != nil {
				return Evidence{}, err
			}
			if canonical.Hash == rec.BlockHash {
				at, err := quantity(canonical.Timestamp)
				if err != nil || at > timestamp {
					return Evidence{}, errors.New("invalid finalized transfer timestamp")
				}
				return Evidence{"settled", "finalized_transfer", int64(at)}, nil
			}
		}
	}
	if timestamp >= validBefore {
		var used string
		data := "0x" + keccak("authorizationState(address,bytes32)")[:8] + wordAddress(a.From)[2:] + a.Nonce[2:]
		if err := r.call(ctx, "eth_call", []any{map[string]string{"to": Asset, "data": data}, map[string]any{"blockHash": head.Hash, "requireCanonical": true}}, &used); err != nil {
			return Evidence{}, err
		}
		if used == "0x"+strings.Repeat("0", 64) {
			return Evidence{State: "expired", Reason: "finalized_unused_nonce"}, nil
		}
		if used != "0x"+strings.Repeat("0", 63)+"1" {
			return Evidence{}, errors.New("invalid authorization state")
		}
	}
	return Evidence{State: "unknown", Reason: "settlement_unconfirmed"}, nil
}

func (r RPC) FindTransfer(ctx context.Context, a Authorization) (string, error) {
	validAfter, err := strconv.ParseUint(a.ValidAfter, 10, 64)
	if err != nil {
		return "", ErrInput
	}
	validBefore, err := strconv.ParseUint(a.ValidBefore, 10, 64)
	if err != nil {
		return "", ErrInput
	}
	var head block
	if err := r.call(ctx, "eth_getBlockByNumber", []any{"finalized", false}, &head); err != nil {
		return "", err
	}
	height, err := quantity(head.Number)
	if err != nil {
		return "", err
	}
	stamp, err := quantity(head.Timestamp)
	if err != nil || stamp < validBefore {
		return "", err
	}
	nextAfter := func(target uint64) (uint64, error) {
		lo, hi := uint64(0), height
		for lo < hi {
			mid := lo + (hi-lo)/2
			var b block
			if err := r.call(ctx, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", mid), false}, &b); err != nil {
				return 0, err
			}
			stamp, err := quantity(b.Timestamp)
			if err != nil {
				return 0, err
			}
			if stamp < target {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return lo, nil
	}
	first, err := nextAfter(validAfter + 1)
	if err != nil {
		return "", err
	}
	end, err := nextAfter(validBefore)
	if err != nil || end <= first {
		return "", err
	}
	// shortcut: standard Base authorization windows span far fewer blocks than this RPC limit.
	if end-first > 2048 {
		return "", errors.New("authorization window exceeds reconciliation log limit")
	}
	var logs []struct {
		TransactionHash string `json:"transactionHash"`
	}
	filter := map[string]any{"address": Asset, "fromBlock": fmt.Sprintf("0x%x", first), "toBlock": fmt.Sprintf("0x%x", end-1),
		"topics": []string{"0x" + keccak("AuthorizationUsed(address,bytes32)"), wordAddress(a.From), a.Nonce}}
	if err := r.call(ctx, "eth_getLogs", []any{filter}, &logs); err != nil {
		return "", err
	}
	if len(logs) == 1 && hashPattern.MatchString(logs[0].TransactionHash) {
		return logs[0].TransactionHash, nil
	}
	return "", nil
}
