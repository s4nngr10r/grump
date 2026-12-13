package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"grump/internal/x402"
)

func main() {
	addr := os.Getenv("GRUMP_SIGNER_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		log.Fatal("signer must listen on a loopback IP")
	}
	sign, payer, err := x402.LocalSigner(os.Getenv("GRUMP_DEV_SIGNER_KEY"))
	if err != nil {
		log.Fatal("invalid development signer key")
	}
	if len(os.Args) == 2 && os.Args[1] == "payer" {
		fmt.Println(payer)
		return
	}
	if len(os.Args) != 1 {
		log.Fatal("usage: grump-signer [payer]")
	}
	handler, err := x402.SignerHandler(payer, os.Getenv("GRUMP_SIGNER_TOKEN"), sign)
	if err != nil {
		log.Fatal("invalid signer payer or token")
	}
	server := http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	log.Printf("signer listening on %s with payer %s", addr, payer)
	log.Fatal(server.ListenAndServe())
}
