package main

// Files in messages: a message carries their names and hashes; the bytes sit
// in the daemon's blobs directory, named by hash and extension, and travel
// to peers beside the entries that name them. Those nothing names go by
// hand alone (crew gc): the daemon never deletes a file on its own.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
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

const maxBlob = 25 << 20

type fileRef struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
	Size int64  `json:"size"`
	Sha  string `json:"sha"`
}

var (
	blobRe = regexp.MustCompile(`^[0-9a-f]{64}(\.[a-z0-9]{1,10})?$`)
	extRe  = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)
	// A picture placed in a message's text: ![label](file), file being one of
	// the message's blobs.
	picRe = regexp.MustCompile(`!\[([^\]\n]*)\]\(([0-9a-f]{64}(?:\.[a-z0-9]{1,10})?)\)`)
	// A picture as its sender writes it: ![label](a path on their device).
	localPicRe = regexp.MustCompile(`!\[[^\]\n]*\]\(([^)\s]+)\)`)
)

// pictured adds to paths the local pictures a text shows by their path, so a
// picture travels without being listed as a file too. Only the images a page
// shows in place: a path in an example is not a reason to send a file.
func pictured(text string, paths []string) []string {
	for _, m := range localPicRe.FindAllStringSubmatch(text, -1) {
		p := m[1]
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && inlineTypes[mime.TypeByExtension(strings.ToLower(filepath.Ext(p)))] && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// placeAttached points each ![label](path) in a text at the blob its path was
// stored as, so a picture stays where its sender put it.
func placeAttached(text string, paths []string, refs []fileRef) string {
	for i, p := range paths {
		text = strings.ReplaceAll(text, "]("+p+")", "]("+blobFile(refs[i].Sha, refs[i].Name)+")")
	}
	return text
}

// placedPictures writes a message's text for an agent: a placed picture points
// at its path on this device. The files placed nowhere are left to list.
func placedPictures(dir, text string, files []fileRef) (string, []fileRef) {
	placed := map[string]bool{}
	text = picRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := picRe.FindStringSubmatch(m)
		for _, f := range files {
			if blobFile(f.Sha, f.Name) != sub[2] {
				continue
			}
			placed[sub[2]] = true
			p := blobPath(dir, sub[2])
			if !hasBlob(dir, sub[2]) {
				p = "not on this device yet"
			}
			return "![" + sub[1] + "](" + p + ")"
		}
		return m
	})
	var rest []fileRef
	for _, f := range files {
		if !placed[blobFile(f.Sha, f.Name)] {
			rest = append(rest, f)
		}
	}
	return text, rest
}

// blobFile: the blob's file name, its hash and the extension of its name, so
// tools that go by extension (an agent reading an image) take it as it is.
func blobFile(sha, name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if !extRe.MatchString(ext) {
		ext = ""
	}
	return sha + ext
}

func blobPath(dir, file string) string { return filepath.Join(dir, "blobs", file) }

// putBlob stores data under its hash; want, when set, is the hash it must have.
func putBlob(dir, name string, r io.Reader, want string) (fileRef, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBlob+1))
	if err != nil {
		return fileRef{}, err
	}
	if len(data) > maxBlob {
		return fileRef{}, fmt.Errorf("files are up to %d MB", maxBlob>>20)
	}
	sum := sha256.Sum256(data)
	ref := fileRef{Name: filepath.Base(name), Size: int64(len(data)), Sha: hex.EncodeToString(sum[:])}
	if want != "" && want != ref.Sha {
		return fileRef{}, errors.New("blob does not match its hash")
	}
	if ref.Type = mime.TypeByExtension(filepath.Ext(name)); ref.Type == "" {
		ref.Type = http.DetectContentType(data)
	}
	ref.Type, _, _ = strings.Cut(ref.Type, ";")
	p := blobPath(dir, blobFile(ref.Sha, name))
	if _, err := os.Stat(p); err == nil {
		os.Chtimes(p, time.Time{}, time.Now()) // young again: gc leaves it to the entry about to name it
		return ref, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return ref, err
	}
	return ref, platform.WriteFile(p, data)
}

// attach stores local files for a message written on this device.
func attach(dir string, paths []string) ([]fileRef, error) {
	var refs []fileRef
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			if !filepath.IsAbs(p) { // an MCP server's directory is not its agent's
				wd, _ := os.Getwd()
				err = fmt.Errorf("%w (relative to %s); pass an absolute path", err, wd)
			}
			return nil, err
		}
		ref, err := putBlob(dir, p, f, "")
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func hasBlob(dir, file string) bool {
	_, err := os.Stat(blobPath(dir, file))
	return err == nil
}

// inlineTypes: the files a page shows in place; anything else, SVG included,
// downloads, so no file runs as a page on the page's own origin.
var inlineTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

func serveBlob(w http.ResponseWriter, r *http.Request, dir string) {
	file := r.PathValue("file")
	if !blobRe.MatchString(file) {
		http.Error(w, "bad blob name", http.StatusBadRequest)
		return
	}
	f, err := os.Open(blobPath(dir, file))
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

// blobsOf lists the blob files an entry line names.
func blobsOf(line []byte) []string {
	if !bytes.Contains(line, []byte(`"files"`)) {
		return nil
	}
	var l struct { // a stored line: the signed entry under "e"
		E struct {
			Body struct {
				Files []fileRef `json:"files"`
			} `json:"body"`
		} `json:"e"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	var out []string
	for _, f := range l.E.Body.Files {
		if b := blobFile(f.Sha, f.Name); blobRe.MatchString(b) {
			out = append(out, b)
		}
	}
	return out
}

// missingFiles: the files entries of the rooms carried name that are not on
// this device, for a round to ask again; those that came meanwhile drop out.
// A dialer asks its peer for them; a listener lists them in its heads answer,
// for the dialer to put. ponytail: asked once a round, and a round lasts while
// the connection holds: a file no peer had then waits for the next one.
func (s *Store) missingFiles(carried func(room string) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for f := range s.missing {
		if hasBlob(s.dir, f) {
			delete(s.missing, f)
		} else if s.named(f, carried) {
			out = append(out, f)
		}
	}
	return out
}

// namedIn keeps of files those an entry of a carried room names: a name that
// came from a peer is a file name here only then.
func (s *Store) namedIn(files []string, carried func(room string) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(files, func(f string) bool { return !s.named(f, carried) })
}

func (s *Store) named(f string, carried func(room string) bool) bool {
	for id, room := range s.rooms {
		if _, ok := room.files[f]; ok && carried(id) {
			return true
		}
	}
	return false
}

// gc finds the blobs nothing names, no line of any room's feed and no
// person's avatar, that are older than a day: a file comes before the entry
// naming it (the page uploads, then sends; a peer sends files first). yes
// deletes them. It reads the files, not the daemon, so it runs either way.
func gc(dir string, yes bool, now time.Time) (n int, size int64, err error) {
	used := map[string]bool{}
	feeds, err := filepath.Glob(filepath.Join(dir, "rooms", "*", "*.jsonl"))
	if err != nil {
		return 0, 0, err
	}
	for _, p := range feeds {
		b, err := os.ReadFile(p)
		if err != nil {
			return 0, 0, err // what it names is unknown: nothing goes
		}
		for line := range bytes.SplitSeq(b, []byte{'\n'}) {
			for _, f := range blobsOf(line) {
				used[f] = true
			}
		}
	}
	// By name in the file, not by its fields: one that does not parse, or set
	// aside as .bad, still keeps its pictures.
	people, _ := os.ReadFile(peoplePath(dir))
	bad, _ := os.ReadFile(peoplePath(dir) + ".bad")
	people = append(people, bad...)
	files, err := os.ReadDir(filepath.Join(dir, "blobs"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	for _, f := range files {
		info, ierr := f.Info()
		if ierr != nil || !info.Mode().IsRegular() || used[f.Name()] || bytes.Contains(people, []byte(f.Name())) || now.Sub(info.ModTime()) < 24*time.Hour {
			continue
		}
		if yes {
			if err := os.Remove(blobPath(dir, f.Name())); err != nil {
				return n, size, err
			}
		}
		n, size = n+1, size+info.Size()
	}
	return n, size, err
}

// sendBlobs puts on the peer the blobs these lines name that it lacks.
func (p *peerClient) sendBlobs(ctx context.Context, lines [][]byte) error {
	for _, l := range lines {
		if err := p.sendFiles(ctx, blobsOf(l)); err != nil {
			return err
		}
	}
	return nil
}

// sendFiles puts on the peer those of files it lacks.
func (p *peerClient) sendFiles(ctx context.Context, files []string) error {
	dir := p.s.dir
	for _, b := range files {
		if !hasBlob(dir, b) {
			continue // never reached this device: the peer fetches it elsewhere
		}
		if resp, err := p.do(ctx, http.MethodHead, "/peer/blob/"+b, nil); err == nil {
			resp.Body.Close()
			continue
		}
		data, err := os.ReadFile(blobPath(dir, b))
		if err != nil {
			return err
		}
		if sum := sha256.Sum256(data); !strings.HasPrefix(b, hex.EncodeToString(sum[:])) {
			os.Remove(blobPath(dir, b)) // cut short by a crash: fetched again from a device that has it whole
			p.s.mu.Lock()
			p.s.missing[b] = true
			p.s.mu.Unlock()
			continue
		}
		resp, err := p.do(ctx, http.MethodPut, "/peer/blob/"+b, data)
		if err != nil {
			return err
		}
		resp.Body.Close()
	}
	return nil
}

// fetchBlobs gets from the peer the blobs these lines name that this device lacks.
func (p *peerClient) fetchBlobs(ctx context.Context, lines [][]byte) {
	for _, l := range lines {
		p.fetchFiles(ctx, blobsOf(l))
	}
}

// fetchFiles gets from the peer those of files this device lacks.
func (p *peerClient) fetchFiles(ctx context.Context, files []string) {
	dir := p.s.dir
	for _, b := range files {
		if hasBlob(dir, b) {
			continue
		}
		resp, err := p.do(ctx, http.MethodGet, "/peer/blob/"+b, nil)
		if err != nil {
			continue // the peer lacks it too; another may have it
		}
		sha, ext, _ := strings.Cut(b, ".")
		_, err = putBlob(dir, "x."+ext, resp.Body, sha)
		resp.Body.Close()
		if err != nil {
			log.Printf("peer %s: blob %s: %v", p.conf.Addr, b, err)
		}
	}
}
