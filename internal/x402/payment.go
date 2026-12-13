package x402

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const Network = "eip155:8453"
const Asset = "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"

var sigPattern = regexp.MustCompile("^0x[0-9a-fA-F]{130}$")
var hashPattern = regexp.MustCompile("^0x[0-9a-fA-F]{64}$")
var outbound = &http.Client{
	Timeout:       8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var ErrInput = errors.New("invalid x402 input")

type Intent struct {
	Requirement Requirement `json:"requirement"`
	Resource    string      `json:"resource"`
}

type Requirement struct {
	Scheme            string `json:"scheme"`
	Network           string `json:"network"`
	Amount            string `json:"amount"`
	Asset             string `json:"asset"`
	PayTo             string `json:"payTo"`
	MaxTimeoutSeconds int64  `json:"maxTimeoutSeconds"`
	Extra             Extra  `json:"extra"`
}

type Extra struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Transfer string `json:"assetTransferMethod,omitempty"`
	Flow     string `json:"paymentFlow,omitempty"`
}

func DecodeChallenge(header string, choice int) (Intent, error) {
	var challenge struct {
		Version  int `json:"x402Version"`
		Resource struct {
			URL string `json:"url"`
		} `json:"resource"`
		Accepts []Requirement `json:"accepts"`
	}
	if len(header) > 32768 {
		return Intent{}, ErrInput
	}
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil || json.Unmarshal(raw, &challenge) != nil || challenge.Version != 2 || choice < 0 || choice >= len(challenge.Accepts) {
		return Intent{}, ErrInput
	}
	i := Intent{Requirement: challenge.Accepts[choice], Resource: challenge.Resource.URL}
	_, err = i.Validate()
	return i, err
}

func (i Intent) Validate() (int64, error) {
	r := i.Requirement
	amount, err := strconv.ParseInt(r.Amount, 10, 64)
	u, urlErr := url.Parse(i.Resource)
	if err != nil || amount <= 0 || strconv.FormatInt(amount, 10) != r.Amount ||
		urlErr != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(i.Resource) > 2048 ||
		r.Scheme != "exact" || r.Network != Network || !strings.EqualFold(r.Asset, Asset) || !ValidAddress(r.PayTo) ||
		r.MaxTimeoutSeconds < 1 || r.MaxTimeoutSeconds > 300 ||
		r.Extra.Name != "USD Coin" || r.Extra.Version != "2" ||
		(r.Extra.Transfer != "" && r.Extra.Transfer != "eip3009") ||
		(r.Extra.Flow != "" && r.Extra.Flow != "authorization") {
		return 0, ErrInput
	}
	return amount, nil
}

type Authorization struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Value       string `json:"value"`
	ValidAfter  string `json:"validAfter"`
	ValidBefore string `json:"validBefore"`
	Nonce       string `json:"nonce"`
}

func post(ctx context.Context, endpoint, token string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := outbound.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream HTTP status %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20+1))
	if err != nil {
		return err
	}
	if len(data) > 2<<20 {
		return fmt.Errorf("upstream response too large")
	}
	return json.Unmarshal(data, output)
}

func (i Intent) SignatureHeader(a Authorization, signature string) (string, error) {
	raw, err := json.Marshal(map[string]any{
		"x402Version": 2,
		"resource":    map[string]string{"url": i.Resource},
		"accepted":    i.Requirement,
		"payload":     map[string]any{"signature": signature, "authorization": a},
	})
	return base64.StdEncoding.EncodeToString(raw), err
}

func ValidHash(hash string) bool { return hashPattern.MatchString(hash) }
func ValidAddress(v string) bool {
	return address.MatchString(v) && v != "0x0000000000000000000000000000000000000000"
}

var address = regexp.MustCompile("^0x[0-9a-fA-F]{40}$")
