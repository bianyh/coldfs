package cli

import (
	"context"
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
	Live *mount.Health `json:"live,omitempty"`
}

func readStatus(path string) (snapshot, error) {
	var r snapshot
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
Files               %d    directories %d    symlinks %d
Logical size        %s
Physical allocation %s   (database, WAL and shared memory)
Unique payloads     %s
Deduplication       %s saved
Compression         %s saved
Blocks              %d unique, %d compressed, %d references
Unlinked inodes     %d
`, r.Mode(), r.Files, r.Directories, r.Symlinks, human(r.Logical), human(r.Allocated), human(r.Stored), human(r.DedupSaved), human(r.CompressionSaved), r.Objects, r.Compressed, r.Blocks, r.Orphans)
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

var dashboard = template.Must(template.New("status").Funcs(template.FuncMap{"bytes": human}).Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>ColdFS storage report</title>
<style>body{background:#f4f7f9;color:#13283b;margin:8vh auto;padding:0 6%;max-width:960px;font:17px/1.55 system-ui}header,section{display:flex;align-items:center;justify-content:space-between;gap:16px;flex-wrap:wrap}header{border-bottom:1px solid #bdcbd7;margin-bottom:36px}article{background:white;border:1px solid #dae2ea;border-radius:16px;flex:1;min-width:195px;padding:22px}strong{font-size:1.7rem;display:block}b{color:#006553}h1{font-size:1.9rem}progress{width:100%;accent-color:#007c71;height:22px}small{color:#465f73}footer{border-top:1px solid #bdcbd7;margin-top:32px;padding-top:14px}</style>
<header><h1>ColdFS · Storage report</h1><b>{{.Mode}}</b></header>
<section><article>Logical size<strong>{{bytes .Logical}}</strong></article><article>Physical allocation<strong>{{bytes .Allocated}}</strong></article><article>Unique payloads<strong>{{bytes .Stored}}</strong></article></section>
<h2>Block usage</h2><progress aria-label="Compressed blocks" value="{{.Compressed}}" max="{{if .Objects}}{{.Objects}}{{else}}1{{end}}"></progress>
<p>{{.Compressed}} of {{.Objects}} unique blocks compressed · {{.Blocks}} references</p>
<section><article>Saved by deduplication<strong>{{bytes .DedupSaved}}</strong></article><article>Saved by compression<strong>{{bytes .CompressionSaved}}</strong></article></section>
<p>{{.Files}} files · {{.Directories}} directories · {{.Symlinks}} symlinks · {{.Orphans}} unlinked inodes</p>
{{if .Live}}<p>Cache {{bytes .CacheBytes}} · {{.CacheHits}} hits · {{.CacheMisses}} misses</p>{{if .Live.Error}}<p>Maintenance error {{.Live.Error}}</p>{{end}}{{end}}
<footer><small>Snapshot. Logical size counts each linked inode once. Allocation includes database overhead and journal files. Payload savings exclude sparse regions.</small></footer></html>`))
