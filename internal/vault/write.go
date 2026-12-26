package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// renameFile is swapped in tests to rehearse a failing replace.
var renameFile = os.Rename

// WriteSealed encrypts plain and puts it at path, replacing whatever is there
// in one step so a crash can never leave a half-written file.
func WriteSealed(path string, plain []byte) error {
	return WriteSealedInDir("", path, plain)
}

// WriteSealedInDir encrypts plain using dir's portable key file and atomically
// writes it to path.
func WriteSealedInDir(dir, path string, plain []byte) error {
	sealed, err := SealInDir(dir, plain)
	if err != nil {
		return err
	}
	return writeAtomic(path, sealed)
}

// WritePlain atomically replaces a readable settings file. Callers must remove
// credentials before passing data here.
func WritePlain(path string, plain []byte) error {
	return writeAtomic(path, plain)
}

func writeAtomic(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".aisense-atomic-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	// Flush to disk before the rename: without this, a crash between a
	// successful rename and the OS writing back dirty pages can leave the
	// renamed file present but truncated, defeating the "never half-written"
	// guarantee this function promises.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func replaceFile(tmp, path string) error {
	var err error
	for wait := 10 * time.Millisecond; ; wait *= 2 {
		if err = renameFile(tmp, path); err == nil {
			return nil
		}
		if os.IsNotExist(err) || wait > 320*time.Millisecond {
			break
		}
		time.Sleep(wait)
	}
	return fmt.Errorf("vault: could not replace %s: %w", path, err)
}
