package shared

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
)

func JSONBytes(v any) []byte { b, _ := json.Marshal(v); return b }

func JSON(v any) string { return string(JSONBytes(v)) }

func JSONHash(v any) string {
	h := sha256.Sum256(JSONBytes(v))
	return hex.EncodeToString(h[:])
}

type jsonByteCounter int

func (n *jsonByteCounter) Write(p []byte) (int, error) {
	*n += jsonByteCounter(len(p))
	return len(p), nil
}

// Use the standard encoder's exact byte count without retaining a serialized
// copy. Encode appends one newline that Marshal does not include.
func JSONSize(v any) int {
	var n jsonByteCounter
	if json.NewEncoder(&n).Encode(v) != nil {
		return 0
	}
	return int(n) - 1
}

func Parse(s any, d any) any {
	return parseJSON(strings.NewReader(strings.TrimPrefix(Str(s), "\ufeff")), d)
}

// Some Windows editors and upstreams prefix UTF-8 JSON with a byte order mark.
func TrimJSONBOM(b []byte) []byte { return bytes.TrimPrefix(b, []byte("\ufeff")) }

func ParseBytes(b []byte, d any) any {
	return parseJSON(bytes.NewReader(TrimJSONBOM(b)), d)
}

func parseJSON(reader io.Reader, d any) any {
	var v any
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	if decoder.Decode(&v) != nil {
		return d
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return d
	}
	return v
}
