package credential

// Private rejects the published Compose credentials wherever signing is enabled.
func Private(token string) bool {
	return len(token) >= 16 && token != "local-demo-agent-token" && token != "local-demo-operator-token"
}
