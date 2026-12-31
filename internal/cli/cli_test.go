package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bianyh/coldfs/internal/store"
)

func run(t *testing.T, args ...string) []byte {
	t.Helper()
	var out, stderr bytes.Buffer
	if err := Run(t.Context(), args, &out, &stderr, "test"); err != nil {
		t.Fatalf("%q: %v %s", args, err, stderr.String())
	}
	return out.Bytes()
}
func refused(t *testing.T, args ...string) {
	t.Helper()
	var out bytes.Buffer
	if err := Run(t.Context(), args, &out, &out, "test"); err == nil {
		t.Fatalf("allowed %q", args)
	}
}

func protectedDir() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("SystemRoot")
	}
	return "/etc"
}
func TestInvalidCommands(t *testing.T) {
	for _, args := range [][]string{{"missing"}, {"init"}, {"export", "a"}, {"status", "a", "--html", "--json"}, {"status", "a", "--watch", "-1"}, {"scan", "--days"}, {"scan", "--days", "NaN", "a"}, {"scan", "a", "--level", "-2"}, {"restore", "a"}, {"restore", "--all", "a", "b"}, {"scan", "--unknown", "x"}, {"mount", "x", "y", "--interval", "0"}, {"init", filepath.Join(protectedDir(), "forbidden")}, {"mount", "/usr", "/bin"}} {
		refused(t, args...)
	}
	run(t, "--help")
	run(t, "scan", "-h")
	run(t, "--version")
	sample, err := os.ReadFile("../../examples/policy.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sample, run(t, "policy")) {
		t.Error("policy example is stale")
	}
}

func TestLifecycle(t *testing.T) {
	dir := t.TempDir()
	db, src, dst := filepath.Join(dir, "db"), filepath.Join(dir, "original"), filepath.Join(dir, "recovered")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("storage\x00"), 200000)
	if err := os.WriteFile(filepath.Join(src, "-a"), data, 0644); err != nil {
		t.Fatal(err)
	}
	preview := run(t, "plan", src, "--estimate", "--days", "0")
	if !bytes.Contains(preview, []byte("from Zstd")) || !bytes.Contains(preview, []byte("payload / source allocation")) {
		t.Fatal(string(preview))
	}
	run(t, "init", db)
	refused(t, "init", db)
	refused(t, "import", db, db)
	refused(t, "import", db, protectedDir())
	run(t, "import", db, src)
	refused(t, "import", db, src)
	if !strings.Contains(string(run(t, "ls", db, "/")), "-a") {
		t.Error("missing name")
	}
	if !bytes.Equal(run(t, "cat", db, "--", "-a"), data) {
		t.Fatal("stream mismatch")
	}
	refused(t, "cat", db, "../escape")
	var dry store.ScanReport
	if err := json.Unmarshal(run(t, "scan", db, "--json", "--days=0", "--dry-run", "--verbose"), &dry); err != nil || !dry.DryRun || dry.Candidates == 0 || dry.Compressed != 0 {
		t.Fatal(err, dry)
	}
	run(t, "scan", "--config", "../../examples/policy.json", db, "--days", "0", "--min-kib", "0")
	count := func() int64 {
		var stats store.Stats
		if err := json.Unmarshal(run(t, "status", db, "--json"), &stats); err != nil {
			t.Fatal(err)
		}
		return stats.Compressed
	}
	if count() == 0 {
		t.Fatal("scan did nothing")
	}
	if !bytes.Contains(run(t, "status", db, "--html"), []byte("<progress")) {
		t.Fatal("dashboard missing")
	}
	if !bytes.Contains(run(t, "status", db), []byte("Physical allocation")) {
		t.Fatal("text status missing")
	}
	run(t, "restore", db, "--", "-a")
	if count() != 0 {
		t.Fatal("restore incomplete")
	}
	run(t, "scan", db, "--days", "0")
	run(t, "restore", db, "--all")
	run(t, "check", db, "--json")
	backup := filepath.Join(dir, "backup")
	run(t, "backup", db, backup)
	run(t, "check", backup)
	run(t, "export", backup, dst)
	if got, err := os.ReadFile(filepath.Join(dst, "-a")); err != nil || !bytes.Equal(got, data) {
		t.Fatal(err, "export mismatch")
	}
	refused(t, "export", db, dst)
	refused(t, "export", db, filepath.Join(db, "inside"))
}

func TestPercent(t *testing.T) {
	for _, c := range []struct {
		n, d int64
		want string
	}{{0, 0, "n/a"}, {100, 0, "n/a"}, {1, 3, "33.33%"}, {5, 4, "125.00%"}} {
		if got := percent(c.n, c.d); got != c.want {
			t.Errorf("percent(%d,%d) = %q, want %q", c.n, c.d, got, c.want)
		}
	}
}

func TestReclaimGoals(t *testing.T) {
	dir := t.TempDir()
	db, src := filepath.Join(dir, "db"), filepath.Join(dir, "source")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	var original []byte
	for i := range 17 {
		original = append(original, bytes.Repeat([]byte{byte(i + 1)}, store.BlockSize)...)
	}
	if err := os.WriteFile(filepath.Join(src, "data"), original, 0600); err != nil {
		t.Fatal(err)
	}
	run(t, "init", db)
	run(t, "import", db, src)
	for _, flags := range [][]string{{}, {"--save-mib=-1"}, {"--save-mib=1", "--free-mib=2"}, {"--free-mib=1", "--dry-run"}, {"--save-mib=8796093022209"}} {
		refused(t, append([]string{"reclaim", db}, flags...)...)
	}
	goal := []string{"reclaim", db, "--save-mib=1", "--days=0", "--json", "--verbose"}
	var preview, applied store.ReclaimReport
	if err := json.Unmarshal(run(t, append(goal, "--dry-run")...), &preview); err != nil || !preview.DryRun || !preview.Reached || preview.Committed > 0 || preview.Verified < 1<<20 {
		t.Fatal(err, preview)
	}
	if err := json.Unmarshal(run(t, goal...), &applied); err != nil || applied.DryRun || !applied.Reached || applied.Saved != preview.Verified || applied.Committed != preview.Selected {
		t.Fatal(err, applied)
	}
	if !bytes.Contains(run(t, "reclaim", db, "--free-mib=1"), []byte("reached=true")) {
		t.Fatal("free-space target not reported")
	}
	var out bytes.Buffer
	err := Run(t.Context(), []string{"reclaim", db, "--days=0", "--save-mib=9", "--json"}, &out, &out, "test")
	if !errors.Is(err, store.ErrUnmet) || !json.Valid(out.Bytes()) {
		t.Fatal(err, out.String())
	}
	run(t, "verify", db, src)
}
