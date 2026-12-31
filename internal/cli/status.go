package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"time"

	"github.com/bianyh/coldfs/internal/mount"
	"github.com/bianyh/coldfs/internal/store"
)

type snapshot struct {
	store.Stats
	Generated string        `json:"generated_utc"`
	Live      *mount.Health `json:"live,omitempty"`
}

func readStatus(path string) (snapshot, error) {
	var r snapshot
	r.Generated = time.Now().UTC().Format(time.RFC3339)
	s, err := store.Inspect(path)
	if err != nil {
		return r, err
	}
	defer s.Close()
	r.Stats, err = s.Stats()
	if err == nil {
		r.Live = mount.Runtime(s.Dir)
		if h := r.Live; h != nil {
			r.CacheHits = h.CacheHits
			r.CacheMisses = h.CacheMisses
			r.CacheBytes = h.CacheBytes
		}
	}
	return r, err
}
func human(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	val := float64(n)
	i := 0
	for val >= 1024 && i < len(units)-1 {
		val /= 1024
		i++
	}
	return fmt.Sprintf("%.2f %s", val, units[i])
}

func percent(a, b int64) string {
	if b == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(a)/float64(b))
}

func (r snapshot) Mode() string {
	if r.Importing {
		return "Incomplete import"
	}
	if r.Live == nil {
		return "Offline"
	}
	if r.Live.ReadOnly {
		return "Read only"
	}
	if r.Live.Paused {
		return "Paused for load"
	}
	if r.Live.Running {
		return "Scanning"
	}
	return "Mounted"
}

func status(ctx context.Context, path string, w io.Writer, o options) error {
	for {
		r, err := readStatus(path)
		if err != nil {
			return err
		}
		switch {
		case o.json:
			err = json.NewEncoder(w).Encode(r)
		case o.html:
			return dashboard.Execute(w, r)
		default:
			if o.watch > 0 {
				fmt.Fprint(w, "\x1b[2J\x1b[H")
			}
			_, err = fmt.Fprintf(w, `ColdFS   %s
Format              v%d, %d shift-aligned files
Files               %d    directories %d    symlinks %d
Logical size        %s
Physical allocation %s   (database, WAL and shared memory)
Physical / logical  %s
Unique payloads     %s
Deduplication       %s saved
Compression         %s saved
Blocks              %d unique, %d compressed, %d references
Unlinked inodes     %d
`, r.Mode(), r.Format, r.Aligned, r.Files, r.Directories, r.Symlinks, human(r.Logical), human(r.Allocated), percent(r.Allocated, r.Logical), human(r.Stored), human(r.DedupSaved), human(r.CompressionSaved), r.Objects, r.Compressed, r.Blocks, r.Orphans)
			fmt.Fprintln(w, "Age since use       Logical data     Files")
			for _, band := range r.Age {
				fmt.Fprintf(w, "  %-17s %-16s %d\n", band.Label, human(band.Bytes), band.Files)
			}
			if h := r.Live; h != nil {
				fmt.Fprintf(w, "Cache               %s    %d hits, %d misses\nMount PID           %d\n", human(r.CacheBytes), r.CacheHits, r.CacheMisses, h.PID)
				if !h.LastScan.IsZero() {
					fmt.Fprintf(w, "Last scan           %s   %d compressed, %d promoted\n", h.LastScan.Format(time.RFC3339), h.Report.Compressed, h.Report.Promoted)
				}
				if h.Error != "" {
					fmt.Fprintf(w, "Maintenance error   %s\n", h.Error)
				}
			}
		}
		if err != nil || o.watch == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(o.watch) * time.Second):
		}
	}
}

//go:embed dashboard.html
var page string

var dashboard = template.Must(template.New("status").Funcs(template.FuncMap{
	"bytes":   human,
	"percent": percent,
}).Parse(page))
