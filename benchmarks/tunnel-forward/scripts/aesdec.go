// Command aesdec decrypts one jms enc:v1 credential supplied as JSON on stdin.
// It writes only the plaintext to stdout and never echoes the ciphertext.
// It exists so the benchmark runner can build an in-memory askpass agent from
// the user's existing jms config without copying credentials to disk.
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

type request struct {
	Value    string `json:"value"`
	Host     string `json:"host"`
	Username string `json:"username"`
}

func pbkdf2Key(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	blocks := (keyLen + hLen - 1) / hLen
	dk := make([]byte, 0, blocks*hLen)
	var be [4]byte
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(be[:], uint32(block))
		prf.Write(be[:])
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func decrypt(req request) (string, error) {
	if req.Value == "" {
		return "", nil
	}
	const prefix = "enc:v1:"
	if !strings.HasPrefix(req.Value, prefix) {
		return req.Value, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.Value, prefix))
	if err != nil {
		return "", errors.New("invalid base64 credential")
	}
	const nonceLen = 12
	if len(raw) < nonceLen+16 {
		return "", errors.New("truncated credential")
	}
	key := pbkdf2Key(
		[]byte(req.Host+"|"+req.Username),
		[]byte("jms-credential-v1:"+req.Host+":"+req.Username),
		200000, 32,
	)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("aes init: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("gcm init: %w", err)
	}
	plain, err := gcm.Open(nil, raw[:nonceLen], raw[nonceLen:], nil)
	if err != nil {
		return "", errors.New("credential decryption failed")
	}
	return string(plain), nil
}

func main() {
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read request failed")
		os.Exit(1)
	}
	var req request
	if err := json.Unmarshal(in, &req); err != nil {
		fmt.Fprintln(os.Stderr, "invalid request")
		os.Exit(1)
	}
	out, err := decrypt(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	_, _ = io.WriteString(os.Stdout, out)
}
