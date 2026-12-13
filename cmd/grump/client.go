package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

func command(args []string) error {
	verb, path, key, idem := http.MethodGet, "/v1", "GRUMP_TOKEN", ""
	var payload any
	switch args[0] {
	case "reserve":
		if len(args) < 3 || len(args) > 4 {
			return errors.New(usage)
		}
		f, err := os.Open(args[2])
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 32769))
		if err != nil {
			return err
		}
		if len(data) > 32768 {
			return errors.New("challenge too large")
		}
		choice := 0
		if len(args) == 4 {
			choice, err = strconv.Atoi(args[3])
			if err != nil {
				return err
			}
		}
		idem = args[1]
		payload = map[string]any{"payment_required": strings.TrimSpace(string(data)), "choice": choice}
		verb, path = http.MethodPost, path+"/payments"
	case "get", "sign", "reconcile":
		if len(args) < 2 || len(args) > 3 || (len(args) == 3 && args[0] != "reconcile") {
			return errors.New(usage)
		}
		path += "/payments/" + url.PathEscape(args[1])
		if args[0] != "get" {
			verb, path = http.MethodPost, path+"/"+args[0]
		}
		if args[0] == "reconcile" {
			hash := ""
			if len(args) == 3 {
				hash = args[2]
			}
			payload = map[string]string{"transaction": hash}
		}
	case "pause", "resume":
		if len(args) != 1 {
			return errors.New(usage)
		}
		verb, path, key = http.MethodPut, path+"/circuit-breaker", "GRUMP_OPERATOR"
		payload = map[string]bool{"paused": args[0] == "pause"}
	case "exposure":
		if len(args) != 2 {
			return errors.New(usage)
		}
		path, key = path+"/exposure?scope="+url.QueryEscape(args[1]), "GRUMP_OPERATOR"
	case "audit":
		if len(args) > 2 {
			return errors.New(usage)
		}
		path, key = path+"/audit", "GRUMP_OPERATOR"
		if len(args) == 2 {
			path += "?after=" + url.QueryEscape(args[1])
		}
	default:
		return errors.New(usage)
	}
	base := strings.TrimRight(env("GRUMP_URL", "http://127.0.0.1:8080"), "/")
	if err := endpoint(base); err != nil {
		return err
	}
	token := os.Getenv(key)
	if token == "" {
		return fmt.Errorf("%s is required", key)
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(verb, base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	client := &http.Client{Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 && args[0] == "sign" {
		header := res.Header.Get("PAYMENT-SIGNATURE")
		if header == "" {
			return errors.New("missing payment signature")
		}
		fmt.Println(header)
		return nil
	}
	if _, err := io.Copy(os.Stdout, res.Body); err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("grump returned HTTP %d", res.StatusCode)
	}
	return nil
}
