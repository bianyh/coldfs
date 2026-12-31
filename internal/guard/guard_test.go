//go:build linux || darwin

package guard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, p := range []string{"/", "/tmp", "/dev/fuse", "/proc/version", "/etc/coldfs", "/usr", "/var/lib/docker", "/bin/../etc/ssh", "/lib64/a", "/home", "/root/data", home, home + "/.ssh/store", home + "/.config/coldfs"} {
		if _, err := Path(p, true); err == nil {
			t.Errorf("allowed %q", p)
		}
	}
	good := filepath.Join(home, "data")
	if err := os.Mkdir(good, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Path(good, false); err != nil {
		t.Fatal(err)
	}
	if err := SecureDir(good); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(good, 0755); err != nil {
		t.Fatal(err)
	}
	if SecureDir(good) == nil {
		t.Fatal("public store")
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(good, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := Path(alias, false); err == nil {
		t.Fatal("symlink accepted")
	}
	if _, err := Path(alias+"/store", true); err == nil {
		t.Fatal("symlink ancestor accepted")
	}
	if err := Empty(good); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(good, ".hidden"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if Empty(good) == nil {
		t.Fatal("mount would obscure files")
	}
}

func TestComponents(t *testing.T) {
	for _, n := range []string{"", ".", "..", "a/b", "x\x00y", strings.Repeat("a", 256)} {
		if ValidName(n) == nil {
			t.Error(n)
		}
	}
	if ValidName("abc..x") != nil || ValidName(strings.Repeat("x", 255)) != nil {
		t.Fatal("valid name refused")
	}
	if Separate("/a", "/a/b") == nil || Separate("/b/a", "/b") == nil || Separate("/a", "/a") == nil {
		t.Fatal("overlap")
	}
	if Separate("/a", "/ab") != nil {
		t.Fatal("wrong prefix comparison")
	}
}

func FuzzValidName(f *testing.F) {
	for _, s := range []string{"data", "/a", "../", "..", "a\x00", "..\\foo", "库"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if ValidName(name) == nil {
			got := filepath.Join("/root", name)
			if got == "/root" || filepath.Dir(got) != "/root" || filepath.Base(got) != name {
				t.Fatalf("invalid entry %q", name)
			}
		}
	})
}
