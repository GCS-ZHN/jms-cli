package release

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/binary"
	"fmt"
)

// CNGPublicBlob returns the BCRYPT_ECCPUBLIC_BLOB representation used by the
// Windows CNG ECDsaCng API. Windows PowerShell 5.1 cannot import SPKI
// directly, so installers embed this equivalent encoding of the same key.
func CNGPublicBlob(pub *ecdsa.PublicKey) ([]byte, error) {
	if pub == nil || pub.Curve != elliptic.P384() {
		return nil, fmt.Errorf("release: CNG trust key must be P-384")
	}
	const keySize = 48
	blob := make([]byte, 8+2*keySize)
	binary.LittleEndian.PutUint32(blob[0:4], 0x334b4345) // BCRYPT_ECDSA_PUBLIC_P384_MAGIC, "ECK3"
	binary.LittleEndian.PutUint32(blob[4:8], keySize)
	x := pub.X.FillBytes(make([]byte, keySize))
	y := pub.Y.FillBytes(make([]byte, keySize))
	copy(blob[8:8+keySize], x)
	copy(blob[8+keySize:], y)
	return blob, nil
}
