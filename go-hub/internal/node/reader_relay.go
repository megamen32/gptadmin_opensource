//go:build !readerintegration

package node

func readerRelay() (string, int, string, error) {
	return "became.bezrabotnyi.com", 443, "became.bezrabotnyi.com", nil
}
