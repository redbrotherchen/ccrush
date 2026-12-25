//go:build windows

package crushapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// LockConfigFile on unsupported platforms uses a best-effort lock file.
func LockConfigFile(ctx context.Context, path string) (func(), error) {
	_ = ctx
	if err := os.MkdirAll(filepath.Dir(path+".lock"), 0o755); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", path+".lock", err)
	}
	return func() { _ = f.Close() }, nil
}

// AtomicWriteFile atomically replaces the config file.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".crush-config-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
