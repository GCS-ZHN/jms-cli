package update

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const ReceiptName = "jms-install.receipt"

var receiptNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// installReceipt lists files created beside the executable by the official
// installer. Paths are deliberately relative: relocating the directory keeps
// the installation coherent, and an update can never name a file elsewhere.
type installReceipt struct {
	Binary  string
	Aliases []string
}

func readInstallReceipt(dir string) (installReceipt, error) {
	var r installReceipt
	f, err := os.Open(filepath.Join(dir, ReceiptName))
	if err != nil {
		return r, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1024), 4096)
	if !s.Scan() || s.Text() != "jms-install 1" {
		return r, fmt.Errorf("unsupported installation receipt")
	}
	seen := make(map[string]bool)
	for s.Scan() {
		fields := strings.Split(s.Text(), " ")
		if len(fields) != 2 || (fields[0] != "binary" && fields[0] != "alias") || !receiptNameRE.MatchString(fields[1]) || fields[1] == ReceiptName {
			return installReceipt{}, fmt.Errorf("invalid installation receipt")
		}
		if seen[fields[1]] {
			return installReceipt{}, fmt.Errorf("duplicate installation receipt entry")
		}
		seen[fields[1]] = true
		if fields[0] == "binary" {
			if r.Binary != "" {
				return installReceipt{}, fmt.Errorf("multiple binaries in installation receipt")
			}
			r.Binary = fields[1]
		} else {
			r.Aliases = append(r.Aliases, fields[1])
		}
	}
	if err := s.Err(); err != nil {
		return installReceipt{}, err
	}
	if r.Binary == "" {
		return installReceipt{}, fmt.Errorf("installation receipt has no binary")
	}
	return r, nil
}
