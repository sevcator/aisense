// Package responsehistory retains validated provider replies independently of
// routing caches and debug logging. Files never expire and contain encrypted
// frames, allowing large streams to be saved without buffering them in RAM.
package responsehistory

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/vault"
)

const magic = "AISENSE-RESPONSE\x01"
const maxFrame = 16 << 20

type Record struct {
	Upstream       *config.Upstream `json:"upstream"`
	Protocol       string           `json:"protocol"`
	Endpoint       string           `json:"endpoint,omitempty"`
	Model          string           `json:"model"`
	KeyFingerprint string           `json:"key_fingerprint"`
	UsedKey        string           `json:"used_key,omitempty"`
	Status         int              `json:"status"`
	Headers        http.Header      `json:"headers"`
	ReceivedAt     time.Time        `json:"received_at"`
	CompletedAt    time.Time        `json:"completed_at"`
	BodyBytes      int64            `json:"body_bytes"`
	StartMS        float64          `json:"start_ms,omitempty"`
}

type Writer struct {
	file     *os.File
	path     string
	keyDir   string
	bytes    int64
	err      error
	id       [16]byte
	sequence uint64
}

func Root(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".responses"
}

func Begin(configPath string, record Record) (*Writer, error) {
	if record.Upstream == nil || record.Model == "" || record.Status < 200 || record.Status >= 300 {
		return nil, errors.New("response history requires a successful model response")
	}
	now := time.Now().UTC()
	if record.ReceivedAt.IsZero() {
		record.ReceivedAt = now
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	dir := filepath.Join(Root(configPath), now.Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, hex.EncodeToString(nonce[:])+".vault")
	file, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	w := &Writer{file: file, path: path, keyDir: filepath.Dir(configPath), id: nonce}
	if _, w.err = io.WriteString(file, magic); w.err == nil {
		_, w.err = file.Write(nonce[:])
	}
	if w.err == nil {
		var metadata []byte
		metadata, w.err = json.Marshal(record)
		if w.err == nil {
			w.frame(0, metadata)
		}
	}
	if w.err != nil {
		w.Abort()
		return nil, w.err
	}
	return w, nil
}

func (w *Writer) frame(kind byte, data []byte) {
	if w.err != nil {
		return
	}
	var sealed []byte
	envelope := make([]byte, 25, 25+len(data))
	copy(envelope, w.id[:])
	binary.BigEndian.PutUint64(envelope[16:24], w.sequence)
	envelope[24] = kind
	sealed, w.err = vault.SealInDir(w.keyDir, append(envelope, data...))
	w.sequence++
	if w.err != nil {
		return
	}
	if len(sealed) > maxFrame {
		w.err = errors.New("response history frame too large")
		return
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(sealed)))
	if _, w.err = w.file.Write(size[:]); w.err == nil {
		_, w.err = w.file.Write(sealed)
	}
}

func (w *Writer) Write(data []byte) {
	if w == nil || w.file == nil {
		return
	}
	for len(data) > 0 && w.err == nil {
		n := min(len(data), 64<<10)
		w.frame(1, data[:n])
		w.bytes += int64(n)
		data = data[n:]
	}
}

// Commit is called only after inference validation and successful stream EOF.
func (w *Writer) Commit(start ...time.Duration) error {
	if w == nil {
		return nil
	}
	if w.file == nil {
		return errors.New("response history already closed")
	}
	completion := Record{CompletedAt: time.Now().UTC(), BodyBytes: w.bytes}
	if len(start) > 0 && start[0] > 0 {
		completion.StartMS = float64(start[0]) / float64(time.Millisecond)
	}
	footer, _ := json.Marshal(completion)
	w.frame(2, footer)
	if w.err == nil {
		w.err = w.file.Sync()
	}
	if err := w.file.Close(); w.err == nil {
		w.err = err
	}
	w.file = nil
	if w.err == nil {
		w.err = os.Rename(w.path+".tmp", w.path)
	}
	if w.err != nil {
		w.Abort()
	}
	return w.err
}

func (w *Writer) Abort() {
	if w == nil {
		return
	}
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	_ = os.Remove(w.path + ".tmp")
}

// Read streams decrypted output to dst. Incomplete files, reordered frames,
// modified ciphertext and foreign-account vaults are rejected.
func Read(path string, dst io.Writer) (Record, error) {
	var record Record
	file, err := os.Open(path)
	if err != nil {
		return record, err
	}
	defer file.Close()
	header := make([]byte, len(magic))
	if _, err = io.ReadFull(file, header); err != nil || string(header) != magic {
		return record, errors.New("invalid response history header")
	}
	var id [16]byte
	if _, err = io.ReadFull(file, id[:]); err != nil {
		return record, err
	}
	var total int64
	for index := 0; ; index++ {
		var size [4]byte
		if _, err = io.ReadFull(file, size[:]); err != nil {
			return record, fmt.Errorf("incomplete response history: %w", err)
		}
		n := binary.BigEndian.Uint32(size[:])
		if n == 0 || n > maxFrame {
			return record, errors.New("invalid response history frame size")
		}
		sealed := make([]byte, n)
		if _, err = io.ReadFull(file, sealed); err != nil {
			return record, err
		}
		plain, err := vault.OpenInDir(filepath.Dir(filepath.Dir(filepath.Dir(path))), sealed)
		if err != nil {
			return record, err
		}
		if len(plain) < 25 || !bytes.Equal(plain[:16], id[:]) || binary.BigEndian.Uint64(plain[16:24]) != uint64(index) {
			return record, errors.New("invalid response history frame identity or order")
		}
		plain = plain[24:]
		switch plain[0] {
		case 0:
			if index != 0 {
				return record, errors.New("duplicate response history metadata")
			}
			if err := json.Unmarshal(plain[1:], &record); err != nil {
				return record, err
			}
		case 1:
			if index == 0 {
				return record, errors.New("missing response history metadata")
			}
			written, err := dst.Write(plain[1:])
			if err != nil {
				return record, err
			}
			if written != len(plain)-1 {
				return record, io.ErrShortWrite
			}
			total += int64(written)
		case 2:
			var footer Record
			if err := json.Unmarshal(plain[1:], &footer); err != nil {
				return record, err
			}
			if index == 0 || footer.CompletedAt.IsZero() || footer.BodyBytes != total {
				return record, errors.New("invalid response history completion")
			}
			var tail [1]byte
			if n, err := file.Read(tail[:]); n != 0 || err != io.EOF {
				return record, errors.New("data after response history completion")
			}
			record.CompletedAt, record.BodyBytes, record.StartMS = footer.CompletedAt, total, footer.StartMS
			return record, nil
		default:
			return record, errors.New("unknown response history frame")
		}
	}
}
