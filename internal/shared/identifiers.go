package shared

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"regexp"

	googleuuid "github.com/google/uuid"
)

var HexIDPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func Hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func Random(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}

func UUID() string { return googleuuid.NewString() }

func UUIDv7() string { return googleuuid.Must(googleuuid.NewV7()).String() }
