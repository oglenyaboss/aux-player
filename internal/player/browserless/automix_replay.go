//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	replaySchemaVersion = 2
	// replayRendererVersion is bumped whenever engine output or recipe
	// semantics change incompatibly. automix.CacheVersion versions only the
	// metadata cache and is not a renderer compatibility signal.
	replayRendererVersion = 1
	replayDefaultLimit    = int64(500) << 20
	replayMaxFileBytes    = automixPCMLimit + (64 << 10)
	replayExtension       = ".atr"
	replayDirName         = "transitions"
	replayTempPrefix      = ".tmp-"
	replayStaleTempAge    = time.Hour
	replayPairPrefixLen   = 16
)

type replayKeyInput struct {
	AID       string `json:"a"`
	BID       string `json:"b"`
	ARend     string `json:"ar"`
	BRend     string `json:"br"`
	Rate      int    `json:"r"`
	TailStart int64  `json:"ts"`
	TailTotal int64  `json:"tt"`
	TailFrame int    `json:"tf"`
	HeadTotal int64  `json:"ht"`
	HeadFrame int    `json:"hf"`
	TailHash  string `json:"th"`
	HeadHash  string `json:"hh"`
}

type replayTiming struct {
	Recipe       string
	AStart       int64
	AEnd         int64
	BEntry       int64
	BResume      int64
	BridgeFrames int
}

type replayMeta struct {
	Version      int    `json:"v"`
	Renderer     int    `json:"rv"`
	Key          string `json:"k"`
	Recipe       string `json:"rc"`
	AStart       int64  `json:"as"`
	AEnd         int64  `json:"ae"`
	BEntry       int64  `json:"be"`
	BResume      int64  `json:"brs"`
	BridgeFrames int    `json:"bf"`
}

func replayKey(in replayKeyInput) string {
	raw, err := json.Marshal(in)
	if err != nil {
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "aux-replay schema=%d renderer=%d\n", replaySchemaVersion, replayRendererVersion)
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

func replayPairKey(aID, bID string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "aux-replay-pair renderer=%d a=%d:%s b=%d:%s",
		replayRendererVersion, len(aID), aID, len(bID), bID))
	return hex.EncodeToString(sum[:])[:replayPairPrefixLen]
}

func replayCutSample(aStart int64) int64 {
	return (aStart+automixEncoderTrim)/automixFramesPerAU*automixFramesPerAU - automixEncoderTrim
}

func isHexLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isReplayKey(key string) bool { return isHexLen(key, sha256.Size*2) }

func replayDir(root string) string {
	if root == "" {
		return ""
	}
	return filepath.Join(root, replayDirName)
}

func validReplayDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o077 == 0
}

func reclaimStaleReplayTemps(dir string, now time.Time) {
	if !validReplayDir(dir) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), replayTempPrefix) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		if now.Sub(fi.ModTime()) <= replayStaleTempAge {
			continue
		}
		_ = os.Remove(path)
	}
}

func replayFileName(pair, key string) string {
	return pair + "-" + key + replayExtension
}

func parseReplayName(name string) (pair, key string, ok bool) {
	stem, found := strings.CutSuffix(name, replayExtension)
	if !found {
		return "", "", false
	}
	pair, key, found = strings.Cut(stem, "-")
	if !found || !isHexLen(pair, replayPairPrefixLen) || !isReplayKey(key) {
		return "", "", false
	}
	return pair, key, true
}

func replayAEAD(in replayKeyInput) (cipher.AEAD, bool) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, false
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "aux-replay-encryption schema=%d renderer=%d\n", replaySchemaVersion, replayRendererVersion)
	h.Write(raw)
	block, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, false
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, false
	}
	return gcm, true
}

func validReplayTiming(t replayTiming, in replayKeyInput) bool {
	return (in.Rate == 44100 || in.Rate == 48000) &&
		t.Recipe != "" && len(t.Recipe) <= 64 &&
		t.BridgeFrames > 0 && t.BridgeFrames <= automixPCMLimit/4 &&
		t.AStart >= in.TailStart && t.AEnd > t.AStart && t.AEnd <= in.TailTotal &&
		t.BEntry >= 0 && t.BResume > t.BEntry && t.BResume <= int64(in.HeadFrame)
}

func loadReplayTransition(root string, in replayKeyInput) (replayTiming, []byte, bool) {
	var timing replayTiming
	key := replayKey(in)
	if root == "" || key == "" {
		return timing, nil, false
	}
	dir := replayDir(root)
	if !validReplayDir(dir) {
		return timing, nil, false
	}
	path := filepath.Join(dir, replayFileName(replayPairKey(in.AID, in.BID), key))
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > replayMaxFileBytes {
		return timing, nil, false
	}
	f, err := os.Open(path) //nolint:gosec // private cache file inside owned transitions dir
	if err != nil {
		return timing, nil, false
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return timing, nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, replayMaxFileBytes+1))
	if err != nil || len(raw) > replayMaxFileBytes {
		return timing, nil, false
	}
	head, body, found := bytes.Cut(raw, []byte("\n"))
	if !found {
		return timing, nil, false
	}
	meta, ok := decodeReplayMeta(head)
	if !ok {
		return timing, nil, false
	}
	timing = replayTiming{Recipe: meta.Recipe, AStart: meta.AStart, AEnd: meta.AEnd,
		BEntry: meta.BEntry, BResume: meta.BResume, BridgeFrames: meta.BridgeFrames}
	gcm, ok := replayAEAD(in)
	if !ok || meta.Version != replaySchemaVersion || meta.Renderer != replayRendererVersion || meta.Key != key ||
		!validReplayTiming(timing, in) || len(body) != meta.BridgeFrames*4+gcm.Overhead() {
		return timing, nil, false
	}
	plain, err := gcm.Open(nil, nil, body, head)
	if err != nil || len(plain) != meta.BridgeFrames*4 {
		return timing, nil, false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return timing, plain, true
}

func decodeReplayMeta(head []byte) (replayMeta, bool) {
	var meta replayMeta
	dec := json.NewDecoder(bytes.NewReader(head))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&meta); err != nil {
		return meta, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return meta, false
	}
	return meta, true
}

func storeReplayTransition(root string, in replayKeyInput, t replayTiming, bridge []byte) bool {
	key := replayKey(in)
	if root == "" || key == "" || !validReplayTiming(t, in) || len(bridge) != t.BridgeFrames*4 {
		return false
	}
	meta := replayMeta{
		Version: replaySchemaVersion, Renderer: replayRendererVersion, Key: key,
		Recipe: t.Recipe, AStart: t.AStart, AEnd: t.AEnd, BEntry: t.BEntry, BResume: t.BResume,
		BridgeFrames: t.BridgeFrames,
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return false
	}
	gcm, ok := replayAEAD(in)
	if !ok {
		return false
	}
	sealed := gcm.Seal(nil, nil, bridge, raw)
	if len(raw)+1+len(sealed) > replayMaxFileBytes || int64(len(raw)+1+len(sealed)) > replayDefaultLimit {
		return false
	}
	dir := replayDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // resolved AutoMix cache dir
		return false
	}
	if !validReplayDir(dir) {
		return false
	}
	tmp, err := os.CreateTemp(dir, replayTempPrefix+"*")
	if err != nil {
		return false
	}
	tmpName := tmp.Name()
	fail := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		fail()
		return false
	}
	if _, err := tmp.Write(raw); err != nil {
		fail()
		return false
	}
	if _, err := tmp.Write([]byte("\n")); err != nil {
		fail()
		return false
	}
	if _, err := tmp.Write(sealed); err != nil {
		fail()
		return false
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false
	}
	if err := os.Rename(tmpName, filepath.Join(dir, replayFileName(replayPairKey(in.AID, in.BID), key))); err != nil {
		_ = os.Remove(tmpName)
		return false
	}
	evictReplayCache(dir, replayDefaultLimit)
	return true
}

func scanReplayHints(root string) map[string]int64 {
	hints := make(map[string]int64)
	if root == "" {
		return hints
	}
	dir := replayDir(root)
	if !validReplayDir(dir) {
		return hints
	}
	reclaimStaleReplayTemps(dir, time.Now())
	entries, err := os.ReadDir(dir)
	if err != nil {
		return hints
	}
	for _, e := range entries {
		pair, key, ok := parseReplayName(e.Name())
		if !ok {
			continue
		}
		meta, ok := readReplayHeader(filepath.Join(dir, e.Name()))
		if !ok || meta.Key != key || meta.Version != replaySchemaVersion || meta.Renderer != replayRendererVersion ||
			meta.Recipe == "" || len(meta.Recipe) > 64 || meta.BridgeFrames <= 0 ||
			meta.BridgeFrames > automixPCMLimit/4 || meta.AEnd <= meta.AStart {
			continue
		}
		if cut := replayCutSample(meta.AStart); cut > 0 && hints[pair] < cut {
			hints[pair] = cut
		}
	}
	return hints
}

func readReplayHeader(path string) (replayMeta, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > replayMaxFileBytes {
		return replayMeta{}, false
	}
	f, err := os.Open(path) //nolint:gosec // private cache file inside owned transitions dir
	if err != nil {
		return replayMeta{}, false
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return replayMeta{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8192))
	if err != nil {
		return replayMeta{}, false
	}
	head, _, found := bytes.Cut(raw, []byte("\n"))
	if !found {
		return replayMeta{}, false
	}
	return decodeReplayMeta(head)
}

func evictReplayCache(dir string, limit int64) {
	if !validReplayDir(dir) {
		return
	}
	reclaimStaleReplayTemps(dir, time.Now())
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type owned struct {
		name string
		size int64
		mod  time.Time
	}
	var files []owned
	var total int64
	for _, e := range entries {
		if _, _, ok := parseReplayName(e.Name()); !ok {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		files = append(files, owned{e.Name(), fi.Size(), fi.ModTime()})
		total += fi.Size()
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod.Equal(files[j].mod) {
			return files[i].name < files[j].name
		}
		return files[i].mod.Before(files[j].mod)
	})
	for _, f := range files {
		if total <= limit {
			break
		}
		if err := os.Remove(filepath.Join(dir, f.name)); err == nil {
			total -= f.size
		}
	}
}
