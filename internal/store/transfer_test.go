//go:build linux

package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRoundTrip(t *testing.T) {
	s := fresh(t)
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	out := filepath.Join(dir, "out")
	must(t, os.MkdirAll(filepath.Join(in, "bin"), 0755))
	content := bytes.Repeat([]byte("example data\n"), 200000)
	a := filepath.Join(in, "bin", "a")
	must(t, os.WriteFile(a, content, 0751))
	must(t, os.Chmod(a, 0751))
	must(t, unix.Setxattr(a, "user.note", []byte("可读"), 0))
	must(t, os.Link(a, filepath.Join(in, "alias")))
	must(t, os.Symlink("bin/a", filepath.Join(in, "relative")))
	must(t, os.Symlink("/example/broken", filepath.Join(in, "absolute")))
	must(t, os.WriteFile(filepath.Join(in, "\xff"), nil, 0600))
	sparse := filepath.Join(in, "sparse")
	f, err := os.Create(sparse)
	must(t, err)
	_, err = f.WriteAt([]byte("x"), 1<<32)
	must(t, err)
	must(t, f.Close())
	old := time.Now().Add(-7 * day).Truncate(time.Microsecond)
	must(t, os.Chtimes(a, old, old))
	must(t, s.Import(t.Context(), in, ImportOptions{Policy: immediate(), Compress: true}))
	st, err := s.Stats()
	must(t, err)
	if st.Files != 3 || st.Symlinks != 2 || st.Compressed < 1 || st.DedupSaved < 1 {
		t.Fatal(st)
	}
	if _, err = s.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	must(t, s.Export(t.Context(), out))
	if err = s.Export(t.Context(), out); !errors.Is(err, os.ErrExist) {
		t.Error(err)
	}
	exported := filepath.Join(out, "bin", "a")
	left, err := os.Stat(exported)
	must(t, err)
	right, err := os.Stat(filepath.Join(out, "alias"))
	must(t, err)
	if !os.SameFile(left, right) || left.Mode().Perm() != 0751 || !left.ModTime().Equal(old) {
		t.Fatalf("metadata mismatch: %v %v", left, right)
	}
	got, err := os.ReadFile(filepath.Join(out, "relative"))
	must(t, err)
	if !bytes.Equal(got, content) {
		t.Fatal("data changed")
	}
	link, err := os.Readlink(filepath.Join(out, "absolute"))
	must(t, err)
	if link != "/example/broken" {
		t.Fatal(link)
	}
	attr := make([]byte, 32)
	n, err := unix.Getxattr(exported, "user.note", attr)
	must(t, err)
	if string(attr[:n]) != "可读" {
		t.Fatal("lost user attribute")
	}
	fi, err := os.Stat(filepath.Join(out, "sparse"))
	must(t, err)
	if fi.Size() != 1<<32+1 || fi.Sys().(*syscall.Stat_t).Blocks > 1024 {
		t.Fatal("lost sparse ranges")
	}
	dst := filepath.Join(dir, "backup")
	must(t, s.Backup(t.Context(), dst))
	copy, err := Open(dst, 0)
	must(t, err)
	defer copy.Close()
	node, err := copy.Resolve("alias")
	must(t, err)
	var buf bytes.Buffer
	must(t, copy.Stream(t.Context(), node, &buf, false))
	if !bytes.Equal(content, buf.Bytes()) {
		t.Fatal("bad backup")
	}
}

func TestResume(t *testing.T) {
	s := fresh(t)
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "sample"), []byte("contents"), 0600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	opt := ImportOptions{Policy: immediate()}
	if err := s.Import(ctx, dir, opt); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := s.Ready(); !errors.Is(err, ErrIncomplete) {
		t.Fatal(err)
	}
	opt.Resume = true
	if err := s.Import(t.Context(), t.TempDir(), opt); err == nil {
		t.Fatal("wrong source allowed")
	}
	must(t, s.Import(t.Context(), dir, opt))
	must(t, s.Ready())
}
func TestNoSourceEscapeOrPartialExport(t *testing.T) {
	s := fresh(t)
	dir := t.TempDir()
	must(t, os.Symlink("/etc", filepath.Join(dir, "external")))
	must(t, os.WriteFile(filepath.Join(dir, "real"), []byte("contents"), 0600))
	must(t, s.Import(t.Context(), dir, ImportOptions{Policy: immediate()}))
	if _, err := s.Resolve("external/passwd"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatal(err)
	}
	_, err := s.db.Exec("UPDATE objects SET payload=zeroblob(length(payload))")
	must(t, err)
	if _, err = s.Check(t.Context()); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "export")
	if err = s.Export(t.Context(), dst); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	if _, err = os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatal("published damaged export")
	}
}

func TestPlanAndVerify(t *testing.T) {
	s := fresh(t)
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	data := bytes.Repeat([]byte("1234"), 123456)
	must(t, os.WriteFile(a, data, 0600))
	must(t, os.Link(a, b))
	must(t, os.WriteFile(filepath.Join(root, "copy"), data, 0600))
	must(t, os.Symlink("a", filepath.Join(root, "symlink")))
	before, err := os.Stat(a)
	must(t, err)
	p := immediate()
	r, err := Plan(t.Context(), root, p, true)
	must(t, err)
	if r.Hardlinks != 1 || r.Files != 2 || r.Eligible != 2*int64(len(data)) || r.Payload >= int64(len(data)) {
		t.Fatal(r)
	}
	after, err := os.Stat(a)
	must(t, err)
	if before.Sys().(*syscall.Stat_t).Atim != after.Sys().(*syscall.Stat_t).Atim {
		t.Fatal("plan changed source atime")
	}
	must(t, s.Import(t.Context(), root, ImportOptions{Policy: p, Compress: true}))
	got, err := s.Stats()
	must(t, err)
	if got.Stored != r.Payload || got.DedupSaved != r.DedupSaved || got.CompressionSaved != r.ZstdSaved ||
		r.DedupSaved == 0 || r.ZstdSaved == 0 || r.Payload+r.DedupSaved+r.ZstdSaved != r.Logical {
		t.Fatal("wrong estimate", r, got)
	}
	_, err = s.Compare(t.Context(), root)
	must(t, err)
	data[3] = 'Z'
	must(t, os.WriteFile(a, data, 0600))
	must(t, os.Chtimes(a, before.ModTime(), before.ModTime()))
	r, err = s.Compare(t.Context(), root)
	if err == nil || r.Problems == 0 {
		t.Fatal("undetected mutation", r)
	}
}

func TestPlanRejectsSpecial(t *testing.T) {
	dir := t.TempDir()
	must(t, unix.Mkfifo(filepath.Join(dir, "pipe"), 0600))
	r, err := Plan(t.Context(), dir, DefaultPolicy(), false)
	if err == nil || r.Problems != 1 {
		t.Fatal(r, err)
	}
}

func TestSetIDRootIsRefusedBeforeImport(t *testing.T) {
	s := fresh(t)
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0700|os.ModeSetgid))
	fi, err := os.Stat(dir)
	must(t, err)
	if fi.Mode()&os.ModeSetgid == 0 {
		t.Skip("filesystem discarded setgid")
	}
	if _, err = Plan(t.Context(), dir, immediate(), false); err == nil {
		t.Fatal("allowed a set-ID root")
	}
	if err = s.Import(t.Context(), dir, ImportOptions{Policy: immediate()}); err == nil {
		t.Fatal("imported a set-ID root")
	}
	must(t, s.Ready())
}
