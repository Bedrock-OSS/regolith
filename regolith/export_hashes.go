package regolith

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

const ExportHashesPath = "cache/export_hashes.json"

type exportHash struct {
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
	Hash    string `json:"hash"`
}

// ExportHashes remembers the content hash of every exported file, keyed by
// its path in the export target. It's nil when the experiment is off.
var ExportHashes map[string]exportHash
var exportHashesLock sync.Mutex
var ExportHashSkipped atomic.Int64
var ExportHashCopied atomic.Int64

func LoadExportHashes(dotRegolithPath string) {
	ExportHashes = make(map[string]exportHash)
	ExportHashSkipped.Store(0)
	ExportHashCopied.Store(0)
	data, err := os.ReadFile(filepath.Join(dotRegolithPath, ExportHashesPath))
	if err != nil {
		return
	}
	if json.Unmarshal(data, &ExportHashes) != nil {
		ExportHashes = make(map[string]exportHash)
	}
}

func DumpExportHashes(dotRegolithPath string) error {
	data, err := json.Marshal(ExportHashes)
	if err != nil {
		return err
	}
	path := filepath.Join(dotRegolithPath, ExportHashesPath)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// exportedFileIsCurrent tells whether dstPath already holds the content
// srcHash. The record counts only while the destination still has the size
// and modification time it had right after Regolith wrote it.
func exportedFileIsCurrent(dstPath string, dstMeta os.FileInfo, srcHash string) bool {
	exportHashesLock.Lock()
	entry, ok := ExportHashes[dstPath]
	exportHashesLock.Unlock()
	return ok && entry.Hash == srcHash &&
		entry.Size == dstMeta.Size() && entry.ModTime == dstMeta.ModTime().UnixNano()
}

func rememberExportedFile(dstPath string, srcHash string) error {
	dstMeta, err := os.Stat(dstPath)
	if err != nil {
		return err
	}
	exportHashesLock.Lock()
	ExportHashes[dstPath] = exportHash{dstMeta.Size(), dstMeta.ModTime().UnixNano(), srcHash}
	exportHashesLock.Unlock()
	return nil
}
