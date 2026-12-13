package main

import "testing"

func TestSigningConfiguration(t *testing.T) {
	const signer = "private-signer-credential"
	const operator = "private-operator-credential"
	const agent = "private-agent-credential"
	for _, tc := range []struct {
		name, url, key, rpc, op, agent string
		wantSigner, wantError          bool
	}{
		{"unsigned demo", "", "", "", "local-demo-operator-token", "local-demo-agent-token", false, false},
		{"configured", "https://signer.test", signer, "https://rpc.test", operator, agent, true, false},
		{"missing RPC", "https://signer.test", signer, "", operator, agent, false, true},
		{"agent reuse", "https://signer.test", signer, "https://rpc.test", operator, signer, false, true},
		{"operator reuse", "https://signer.test", signer, "https://rpc.test", signer, agent, false, true},
		{"demo agent", "https://signer.test", signer, "https://rpc.test", operator, "local-demo-agent-token", false, true},
		{"demo operator", "https://signer.test", signer, "https://rpc.test", "local-demo-operator-token", agent, false, true},
		{"demo signer", "https://signer.test", "local-demo-agent-token", "https://rpc.test", operator, agent, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := configuredSigner(tc.url, tc.key, tc.rpc, tc.op, map[string]string{"agent": tc.agent})
			if (got != nil) != tc.wantSigner || (err != nil) != tc.wantError {
				t.Fatalf("signer present=%t, error=%v", got != nil, err)
			}
		})
	}
}
