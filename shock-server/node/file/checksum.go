package file

import (
	"crypto/md5"
	"crypto/sha256"
	"fmt"
	"hash"
)

// Hasher computes every checksum Shock stores for file data (md5, sha256)
// in a single pass. Use it as an io.Writer, then call SetChecksums.
type Hasher struct {
	md5    hash.Hash
	sha256 hash.Hash
}

func NewHasher() *Hasher {
	return &Hasher{md5: md5.New(), sha256: sha256.New()}
}

func (h *Hasher) Write(p []byte) (int, error) {
	h.md5.Write(p) // hash.Hash.Write never returns an error
	return h.sha256.Write(p)
}

// SetChecksums stores the hex digests in m under "md5" and "sha256".
func (h *Hasher) SetChecksums(m map[string]string) {
	m["md5"] = fmt.Sprintf("%x", h.md5.Sum(nil))
	m["sha256"] = fmt.Sprintf("%x", h.sha256.Sum(nil))
}
