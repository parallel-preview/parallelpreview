package ai

import "strings"

// dataURL splits a data: URL into its media type and base64 payload.
func dataURL(u string) (mediaType, data string, ok bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	head, payload, found := strings.Cut(u[len("data:"):], ",")
	if !found || !strings.HasSuffix(head, ";base64") {
		return "", "", false
	}
	return strings.TrimSuffix(head, ";base64"), payload, true
}
