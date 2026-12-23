// Package blob is the files in messages: a message carries their names and
// hashes; the bytes sit in the daemon's blobs directory, named by hash and
// extension, and travel to peers beside the entries that name them. Those
// nothing names go by hand alone (crew gc): the daemon never deletes a file
// on its own.
package blob

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

const MaxSize = 25 << 20

type FileRef struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
	Size int64  `json:"size"`
	Sha  string `json:"sha"`
}

var (
	Re    = regexp.MustCompile(`^[0-9a-f]{64}(\.[a-z0-9]{1,10})?$`)
	extRe = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)
	// A picture placed in a message's text: ![label](file), file being one of
	// the message's blobs.
	picRe = regexp.MustCompile(`!\[([^\]\n]*)\]\(([0-9a-f]{64}(?:\.[a-z0-9]{1,10})?)\)`)
	// A picture as its sender writes it: ![label](a path on their device).
	localPicRe = regexp.MustCompile(`!\[[^\]\n]*\]\(([^)\s]+)\)`)
)

// Pictured adds to paths the local pictures a text shows by their path, so a
// picture travels without being listed as a file too. Only the images a page
// shows in place: a path in an example is not a reason to send a file.
func Pictured(text string, paths []string) []string {
	for _, m := range localPicRe.FindAllStringSubmatch(text, -1) {
		p := m[1]
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && inlineTypes[mime.TypeByExtension(strings.ToLower(filepath.Ext(p)))] && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// PlaceAttached points each ![label](path) in a text at the blob its path was
// stored as, so a picture stays where its sender put it.
func PlaceAttached(text string, paths []string, refs []FileRef) string {
	for i, p := range paths {
		text = strings.ReplaceAll(text, "]("+p+")", "]("+File(refs[i].Sha, refs[i].Name)+")")
	}
	return text
}

// PlacedPictures writes a message's text for an agent: a placed picture points
// at its path on this device. The files placed nowhere are left to list.
func PlacedPictures(dir, text string, files []FileRef) (string, []FileRef) {
	placed := map[string]bool{}
	text = picRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := picRe.FindStringSubmatch(m)
		for _, f := range files {
			if File(f.Sha, f.Name) != sub[2] {
				continue
			}
			placed[sub[2]] = true
			p := Path(dir, sub[2])
			if !Has(dir, sub[2]) {
				p = "not on this device yet"
			}
			return "![" + sub[1] + "](" + p + ")"
		}
		return m
	})
	var rest []FileRef
	for _, f := range files {
		if !placed[File(f.Sha, f.Name)] {
			rest = append(rest, f)
		}
	}
	return text, rest
}

// File: the blob's file name, its hash and the extension of its name, so
// tools that go by extension (an agent reading an image) take it as it is.
func File(sha, name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if !extRe.MatchString(ext) {
		ext = ""
	}
	return sha + ext
}

func Path(dir, file string) string { return filepath.Join(dir, "blobs", file) }

var ErrHash = errors.New("blob does not match its hash")

// Put stores data under its hash; want, when set, is the hash it must have, else ErrHash.
func Put(dir, name string, r io.Reader, want string) (FileRef, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxSize+1))
	if err != nil {
		return FileRef{}, err
	}
	if len(data) > MaxSize {
		return FileRef{}, fmt.Errorf("files are up to %d MB", MaxSize>>20)
	}
	sum := sha256.Sum256(data)
	ref := FileRef{Name: filepath.Base(name), Size: int64(len(data)), Sha: hex.EncodeToString(sum[:])}
	if want != "" && want != ref.Sha {
		return FileRef{}, ErrHash
	}
	if ref.Type = mime.TypeByExtension(filepath.Ext(name)); ref.Type == "" {
		ref.Type = http.DetectContentType(data)
	}
	ref.Type, _, _ = strings.Cut(ref.Type, ";")
	p := Path(dir, File(ref.Sha, name))
	if st, err := os.Stat(p); err == nil && st.Size() == ref.Size { // one cut short by a crash is written whole
		os.Chtimes(p, time.Time{}, time.Now()) // young again: gc leaves it to the entry about to name it
		return ref, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return ref, err
	}
	return ref, platform.WriteFile(p, data)
}

// Attach stores local files for a message written on this device.
func Attach(dir string, paths []string) ([]FileRef, error) {
	var refs []FileRef
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			if !filepath.IsAbs(p) { // an MCP server's directory is not its agent's
				wd, _ := os.Getwd()
				err = fmt.Errorf("%w (relative to %s); pass an absolute path", err, wd)
			}
			return nil, err
		}
		ref, err := Put(dir, p, f, "")
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// Has: a name that is no blob's is a path another person's Crew signed in place of a hash, not a file of ours.
func Has(dir, file string) bool {
	if !Re.MatchString(file) {
		return false
	}
	_, err := os.Stat(Path(dir, file))
	return err == nil
}

// inlineTypes: the files a page shows in place; anything else, SVG included,
// downloads, so no file runs as a page on the page's own origin.
var inlineTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

func Serve(w http.ResponseWriter, r *http.Request, dir string) {
	file := r.PathValue("file")
	if !Re.MatchString(file) {
		http.Error(w, "bad blob name", http.StatusBadRequest)
		return
	}
	f, err := os.Open(Path(dir, file))
	if err != nil {
		http.Error(w, "this file has not reached this device yet", http.StatusNotFound)
		return
	}
	defer f.Close()
	typ := mime.TypeByExtension(filepath.Ext(file))
	typ, _, _ = strings.Cut(typ, ";")
	disp := "inline"
	if !inlineTypes[typ] {
		disp, typ = "attachment", "application/octet-stream"
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = file
	}
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": filepath.Base(name)}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	var mod time.Time
	if st, err := f.Stat(); err == nil {
		mod = st.ModTime()
	}
	http.ServeContent(w, r, "", mod, f)
}

// Of lists the blob files an entry line names.
func Of(line []byte) []string {
	if !bytes.Contains(line, []byte(`"files"`)) {
		return nil
	}
	var l struct { // a stored line: the signed entry under "e"
		E struct {
			Body struct {
				Files []FileRef `json:"files"`
			} `json:"body"`
		} `json:"e"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	var out []string
	for _, f := range l.E.Body.Files {
		if b := File(f.Sha, f.Name); Re.MatchString(b) {
			out = append(out, b)
		}
	}
	return out
}
