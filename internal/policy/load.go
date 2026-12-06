package policy

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// file is one policy file as read from disk.
type file struct {
	name string
	data []byte
}

// LoadDir loads every <tenant>.yaml (or .yml) in dir into one snapshot,
// all or nothing (decision 16): one invalid file fails the whole load.
// Other files, hidden files and subdirectories are ignored.
func LoadDir(dir string) (*Snapshot, error) {
	files, err := readDir(dir)
	if err != nil {
		return nil, err
	}
	return build(dir, files)
}

func readDir(dir string) ([]file, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []file
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files = append(files, file{name: e.Name(), data: b})
	}
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.name, b.name) })
	return files, nil
}

// fingerprint identifies the directory's content, to notice changes.
func fingerprint(files []file) [32]byte {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%d\x00", f.name, len(f.data))
		h.Write(f.data)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func build(dir string, files []file) (*Snapshot, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("%s: no policy files (want one <tenant>.yaml per tenant)", dir)
	}
	var errs []error
	ps := make([]*Policy, 0, len(files))
	for _, f := range files {
		p, err := Parse(bytes.NewReader(f.data))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.name, err))
			continue
		}
		// The file name must match the tenant, so a copied file can't
		// silently replace another tenant's policy.
		if base := strings.TrimSuffix(f.name, filepath.Ext(f.name)); p.Tenant != base {
			errs = append(errs, fmt.Errorf("%s: tenant %q does not match the file name", f.name, p.Tenant))
			continue
		}
		ps = append(ps, p)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return NewSnapshot(ps...)
}
