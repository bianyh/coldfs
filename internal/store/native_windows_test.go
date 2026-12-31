package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNTFSMetadata(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "数据")
	must(t, os.WriteFile(name, []byte("sample"), 0600))
	root, err := openSource(nil, dir, true)
	must(t, err)
	defer root.Close()
	var info sourceInfo
	must(t, sourceStat(root, &info))
	if info.Mode&modeMask != 0040000 {
		t.Fatal(info)
	}
	_, err = hostXattrs(root)
	must(t, err)
	for range 8 {
		var before, after sourceInfo
		must(t, statChild(root, filepath.Base(name), &before))
		fd, err := openSource(root, filepath.Base(name), false)
		must(t, err)
		must(t, sourceStat(fd, &after))
		if stamp(before) != stamp(after) || after.Size != 6 {
			t.Fatal(before, after)
		}
		_, err = hostXattrs(fd)
		must(t, err)
		pos, err := nextData(fd, 0)
		must(t, err)
		if pos != 0 {
			t.Fatal(pos)
		}
		must(t, fd.Close())
	}
	must(t, os.WriteFile(name+":Zone.Identifier", []byte("test"), 0600))
	fd, err := openSource(root, filepath.Base(name), false)
	must(t, err)
	defer fd.Close()
	if _, err = hostXattrs(fd); err == nil {
		t.Fatal("alternate stream was ignored")
	}
}
