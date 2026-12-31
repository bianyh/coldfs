package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bianyh/coldfs/internal/guard"
	"github.com/bianyh/coldfs/internal/mount"
	"github.com/bianyh/coldfs/internal/store"
	"golang.org/x/sys/unix"
)

const help = `ColdFS — single-owner Linux cold storage
Usage: coldfs COMMAND [options] [paths]

  plan SOURCE                check eligibility, compatibility and size before import
  verify STORE SOURCE        compare stored bytes, links and metadata to the source
  init STORE                 create a new private store
  import STORE SOURCE        copy a quiescent directory into a fresh store
  unmount VIEW               detach a ColdFS view owned by this user
  mount STORE VIEW           serve through an empty directory (foreground)
  manage SOURCE STORE VIEW   init, compress-on-import, then mount
  scan STORE                 apply the age and access policy offline
  restore STORE FILE         promote the file's blocks to raw (--all for all files)
  status STORE               disk usage, sharing and live mount statistics
  gc STORE                   reclaim unlinked inodes offline
  check STORE                validate SQLite, namespace, references and every digest
  backup STORE NEW_STORE     create and verify an independent compact snapshot
  export STORE NEW_DIR       reconstruct the tree without FUSE
  cat STORE FILE             stream a regular file without following links
  ls STORE [DIR]             list a stored directory
  policy                     print the default JSON policy
  doctor                     check local mount prerequisites
  version                    print version

Use "coldfs COMMAND --help" for options. Paths inside STORE use / separators.
Only status is available on a mounted store. Unmount with fusermount3 -u VIEW.
`

type options struct {
	cfg                                                       string
	days                                                      float64
	level, min, interval                                      int
	compress, resume, dry, json, verbose, all, html, estimate bool
	watch                                                     int
	m                                                         mount.Options
}

func setup(f *flag.FlagSet, cmd string, o *options) {
	switch cmd {
	case "scan", "mount", "manage", "import", "restore", "plan":
		f.StringVar(&o.cfg, "config", "", "read a JSON policy")
		if cmd != "restore" {
			f.Float64Var(&o.days, "days", -1, "override tiers with one threshold in days")
			f.IntVar(&o.level, "level", 0, "Zstandard level hint for a single tier (1–19)")
			f.IntVar(&o.min, "min-kib", -1, "override minimum file size in KiB")
		}
	}
	switch cmd {
	case "import":
		f.BoolVar(&o.compress, "compress", false, "compress eligible blocks inline")
		f.BoolVar(&o.resume, "resume", false, "resume an interrupted import of the same source")
	case "mount", "manage":
		f.BoolVar(&o.m.ReadOnly, "read-only", false, "serve a read-only view without maintenance")
		f.BoolVar(&o.m.NoExec, "noexec", false, "disallow executing files through this mount")
		f.BoolVar(&o.m.NoScan, "no-scan", false, "disable periodic maintenance")
		f.BoolVar(&o.m.Debug, "debug", false, "log FUSE requests (can reveal filenames)")
		f.IntVar(&o.interval, "interval", 0, "seconds between maintenance passes")
	case "scan", "restore":
		if cmd == "restore" {
			f.BoolVar(&o.all, "all", false, "expand all compressed blocks")
		}
		f.BoolVar(&o.dry, "dry-run", false, "report candidates without modifying storage")
		f.BoolVar(&o.verbose, "verbose", false, "show candidates on stderr")
		f.BoolVar(&o.json, "json", false, "machine-readable output")
	case "status":
		f.BoolVar(&o.json, "json", false, "machine-readable output")
		f.BoolVar(&o.html, "html", false, "print a standalone HTML dashboard")
		f.IntVar(&o.watch, "watch", 0, "refresh every N seconds")
	case "check", "plan", "verify":
		if cmd == "plan" {
			f.BoolVar(&o.estimate, "estimate", false, "read file contents to model compressed payload sizes")
		}
		f.BoolVar(&o.json, "json", false, "machine-readable output")
	}
}

// Accept options on either side of path operands. "--" terminates parsing.
func parse(f *flag.FlagSet, args []string) ([]string, error) {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			pos = append(pos, arg)
			continue
		}
		flags = append(flags, arg)
		name, _, assigned := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if v := f.Lookup(name); v != nil && !assigned {
			if b, ok := v.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				i++
				if i >= len(args) {
					return nil, fmt.Errorf("missing value for %s", arg)
				}
				flags = append(flags, args[i])
			}
		}
	}
	return pos, f.Parse(flags)
}
func (o options) policy(f *flag.FlagSet) (store.Policy, error) {
	p := store.DefaultPolicy()
	if o.cfg != "" {
		cfg, err := os.Open(o.cfg)
		if err != nil {
			return p, err
		}
		defer cfg.Close()
		p, err = store.LoadPolicy(cfg)
		if err != nil {
			return p, fmt.Errorf("policy: %w", err)
		}
	}
	set := map[string]bool{}
	f.Visit(func(v *flag.Flag) { set[v.Name] = true })
	if set["days"] || set["level"] {
		if !set["days"] {
			o.days = 30
		}
		if !set["level"] {
			o.level = 6
		}
		p.Tiers = []store.Tier{{Days: o.days, Level: o.level}}
		p.Pressure = false
	}
	if set["min-kib"] {
		p.MinKiB = int64(o.min)
	}
	if set["interval"] {
		p.Interval = o.interval
	}
	return p, p.Validate()
}

func Run(ctx context.Context, args []string, out, stderr io.Writer, version string) (err error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err = io.WriteString(out, help)
		return
	}
	cmd := args[0]
	if cmd == "--version" {
		cmd = "version"
	}
	need, ok := map[string]int{"version": 0, "unmount": 1, "doctor": 0, "policy": 0, "init": 1, "plan": 1, "verify": 2, "import": 2, "mount": 2, "manage": 3, "scan": 1, "restore": 2, "status": 1, "check": 1, "gc": 1, "backup": 2, "export": 2, "cat": 2, "ls": 1}[cmd]
	if !ok {
		return fmt.Errorf("unknown command %q (see coldfs --help)", cmd)
	}
	var o options
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Usage = func() {
		for _, line := range strings.Split(help, "\n") {
			if strings.HasPrefix(line, "  "+cmd+" ") {
				fmt.Fprintf(stderr, "Usage: coldfs %s\n", strings.TrimSpace(line))
				break
			}
		}
		f.PrintDefaults()
	}
	setup(f, cmd, &o)
	paths, err := parse(f, args[1:])
	if err == flag.ErrHelp {
		return nil
	}
	if err != nil {
		return err
	}
	if cmd == "restore" && o.all {
		need = 1
	}
	if cmd == "ls" && len(paths) == 2 {
		need = 2
	}
	if len(paths) != need {
		f.Usage()
		return fmt.Errorf("expected %d path argument(s)", need)
	}
	p, err := o.policy(f)
	if err != nil {
		return err
	}
	o.m.Policy = p
	enc := json.NewEncoder(out)
	switch cmd {
	case "version":
		_, err = fmt.Fprintln(out, "coldfs", version)
		return err
	case "policy":
		enc.SetIndent("", "  ")
		return enc.Encode(p)
	case "doctor":
		return doctor(out)
	case "unmount":
		mp, e := guard.MountedView(paths[0])
		if e != nil {
			return e
		}
		helper := exec.CommandContext(ctx, "fusermount3", "-u", mp)
		helper.Stderr = stderr
		return helper.Run()
	case "plan":
		r, e := store.Plan(ctx, paths[0], p, o.estimate)
		return inventory(out, r, e, o.json, false)
	case "init":
		return store.Init(paths[0])
	case "status":
		if o.watch < 0 || o.watch > 86400 || o.html && (o.json || o.watch > 0) {
			return errors.New("invalid status options")
		}
		return status(ctx, paths[0], out, o)
	case "manage":
		src, e := guard.Path(paths[0], false)
		if e != nil {
			return e
		}
		dir, e := guard.Path(paths[1], true)
		if e != nil {
			return e
		}
		if e = guard.Separate(src, dir); e != nil {
			return e
		}
		mp, e := mount.View(dir, paths[2])
		if e != nil {
			return e
		}
		if e = guard.Separate(src, mp); e != nil {
			return e
		}
		if e = doctor(stderr); e != nil {
			return e
		}
		if r, problem := store.Plan(ctx, src, p, false); problem != nil {
			return inventory(stderr, r, problem, false, false)
		}
		if err = store.Init(dir); err != nil {
			return err
		}
		paths = []string{dir, src, mp}
	}
	s, err := store.Open(paths[0], p.CacheMiB<<20)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	if cmd == "import" || cmd == "manage" {
		if err = s.Import(ctx, paths[1], store.ImportOptions{Policy: p, Resume: o.resume, Compress: o.compress || cmd == "manage"}); err != nil {
			return err
		}
		if cmd == "import" {
			return nil
		}
		if r, problem := s.Compare(ctx, paths[1]); problem != nil {
			return inventory(stderr, r, problem, false, true)
		}
		return mount.Serve(ctx, s, paths[2], o.m)
	}
	if err = s.Ready(); err != nil {
		return err
	}
	switch cmd {
	case "mount":
		return mount.Serve(ctx, s, paths[1], o.m)
	case "verify":
		r, e := s.Compare(ctx, paths[1])
		return inventory(out, r, e, o.json, true)
	case "gc":
		return s.Reap(ctx)
	case "check":
		r, e := s.Check(ctx)
		if e != nil {
			return e
		}
		if o.json {
			return enc.Encode(r)
		}
		_, err = fmt.Fprintf(out, "OK: %d unique blocks, %d bytes verified, %d unlinked inodes\n", r.Objects, r.Bytes, r.Orphans)
	case "cat":
		n, e := s.Resolve(paths[1])
		if e != nil {
			return e
		}
		return s.Stream(ctx, n, out, false)
	case "ls":
		path := "/"
		if len(paths) > 1 {
			path = paths[1]
		}
		n, e := s.Resolve(path)
		if e != nil {
			return e
		}
		if !n.IsDir() {
			return unix.ENOTDIR
		}
		var after uint64
		for {
			list, e := s.List(n.ID, after, 256)
			if e != nil {
				return e
			}
			for _, ent := range list {
				if _, e = fmt.Fprintf(out, "%d\t%06o\t%q\n", ent.ID, ent.Mode, ent.Name); e != nil {
					return e
				}
				after = ent.Cookie
			}
			if len(list) < 256 {
				return nil
			}
		}
	case "backup":
		return s.Backup(ctx, paths[1])
	case "export":
		return s.Export(ctx, paths[1])
	case "scan", "restore":
		opt := store.ScanOptions{DryRun: o.dry}
		if cmd == "restore" {
			opt.Restore = store.Root
			if !o.all {
				n, e := s.Resolve(paths[1])
				if e != nil {
					return e
				}
				if n.Kind() != unix.S_IFREG {
					return errors.New("restore requires a regular file or --all")
				}
				opt.Restore = n.ID
			}
		}
		if o.verbose {
			opt.Progress = func(v store.Progress) {
				fmt.Fprintf(stderr, "object %d (%d bytes) level %d -> %d\n", v.Object, v.Bytes, v.From, v.To)
			}
		}
		r, e := s.Scan(ctx, p, opt)
		if o.json {
			err = enc.Encode(r)
		} else {
			_, err = fmt.Fprintf(out, "dry_run=%v examined=%d candidates=%d compressed=%d promoted=%d low_gain=%d raced=%d net_payload_bytes_saved=%d\n", r.DryRun, r.Examined, r.Candidates, r.Compressed, r.Promoted, r.LowGain, r.Raced, r.Saved)
		}
		return errors.Join(e, err)
	}
	return err
}

func doctor(w io.Writer) error {
	fmt.Fprintf(w, "OS: Linux, UID: %d\n", os.Geteuid())
	var issues []error
	if os.Geteuid() == 0 {
		issues = append(issues, errors.New("run as the store owner without sudo"))
	}
	if err := unix.Access("/dev/fuse", unix.R_OK|unix.W_OK); err != nil {
		issues = append(issues, fmt.Errorf("/dev/fuse: %w", err))
	}
	if p, err := exec.LookPath("fusermount3"); err != nil {
		issues = append(issues, err)
	} else {
		fmt.Fprintln(w, "FUSE helper:", filepath.Clean(p))
	}
	if n, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0); err == nil && n != 0 {
		issues = append(issues, errors.New("NoNewPrivs=1 prevents the setuid mount helper from gaining mount privileges"))
	}
	if len(issues) > 0 {
		return errors.Join(issues...)
	}
	fmt.Fprintln(w, "Prerequisites found. Run the mount integration test to verify kernel policy.")
	return nil
}

func inventory(out io.Writer, r store.Inventory, problem error, jsonMode, verify bool) error {
	if jsonMode {
		return errors.Join(problem, json.NewEncoder(out).Encode(r))
	}
	fmt.Fprintf(out, "Files: %d, directories: %d, symlinks: %d, extra hard links: %d\n", r.Files, r.Directories, r.Symlinks, r.Hardlinks)
	fmt.Fprintf(out, "Logical: %s, allocated source data: %s\n", human(r.Logical), human(r.Allocated))
	if !verify {
		fmt.Fprintf(out, "Eligible by name, age and size: %s\n", human(r.Eligible))
	}
	if r.Estimated {
		fmt.Fprintf(out, "Estimated unique payload: %s (excludes SQLite overhead and journal, dedup window resets: %d)\n", human(r.Payload), r.WindowResets)
		fmt.Fprintf(out, "Estimated savings: %s from deduplication, %s from Zstd\n", human(r.DedupSaved), human(r.ZstdSaved))
		fmt.Fprintf(out, "Payload / logical: %s, payload / source allocation: %s\n", percent(r.Payload, r.Logical), percent(r.Payload, r.Allocated))
	}
	for _, e := range r.Examples {
		fmt.Fprintln(out, e)
	}
	if problem == nil && verify {
		fmt.Fprintln(out, "OK: source and store agree")
	}
	return problem
}
