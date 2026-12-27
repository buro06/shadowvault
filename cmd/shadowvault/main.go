// Command shadowvault backs up and restores files from the command line.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"shadowvault/internal/config"
	"shadowvault/internal/image"
	"shadowvault/internal/repo"
)

// Exit codes, for scripts.
const (
	exitFailed   = 1
	exitUsage    = 2
	exitProblems = 3 // finished, but some items were skipped
)

const usage = `Usage: shadowvault <command> [options]

  init       create a new repository on an SFTP server
  connect    use an existing repository from this computer
  backup     back up a file or folder, or the whole system
  snapshots  list snapshots
  restore    restore a snapshot, or part of one, into an empty folder;
             a system image, into a new .vhdx file, or with -path only
             some of its files
  retention  show or change how many snapshots are kept
  prune      delete snapshots that retention does not keep, and free space
  verify     check the repository
  recovery-file
             save what shadowvault-recovery needs to reach the server

Scheduled backups, which need the service (see shadowvaultd):

  password   give the service the repository password
  job        add or change a scheduled backup
  job-delete delete a scheduled backup, keeping its snapshots
  run        start a scheduled backup now
  cancel     stop the backup the service is running
  status     show scheduled backups and what the service is doing

Run "shadowvault <command> -h" for options. The repository password is read
from SHADOWVAULT_PASSWORD, or asked for. Exit codes: 0 success, 1 failure,
2 wrong usage, 3 finished but some items were skipped.
`

var (
	errUsage    = errors.New("wrong usage")
	errProblems = errors.New("finished, but not everything was included")
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:])

	stop()

	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return
	case errors.Is(err, errUsage):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitUsage)
	case errors.Is(err, errProblems):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitProblems)
	default:
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(exitFailed)
	}
}

func run(ctx context.Context, args []string) error {
	commands := map[string]func(context.Context, []string) error{
		"init":      func(ctx context.Context, a []string) error { return setup(ctx, a, true) },
		"connect":   func(ctx context.Context, a []string) error { return setup(ctx, a, false) },
		"backup":    backup,
		"snapshots": snapshots,
		"restore":   restore,
		"retention": retention,
		"prune":     prune,
		"verify":    verify,

		"recovery-file": recoveryFile,

		"password":   givePassword,
		"job":        saveJob,
		"job-delete": deleteJob,
		"run":        runJob,
		"cancel":     cancelJob,
		"status":     status,
	}

	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return nil
	}

	cmd, ok := commands[args[0]]
	if !ok {
		return fmt.Errorf("%w: unknown command %q\n\n%s", errUsage, args[0], usage)
	}

	return cmd(ctx, args[1:])
}

// parse accepts options before, between and after the positional arguments.
func parse(fs *flag.FlagSet, args []string, positional ...string) ([]string, error) {
	fs.Usage = func() {
		line := "Usage: shadowvault " + fs.Name()
		for _, p := range positional {
			line += " <" + p + ">"
		}

		fmt.Fprintln(fs.Output(), line+" [options]")
		fs.PrintDefaults()
	}

	var got []string

	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}

			return nil, errUsage // the flag package already printed the reason
		}

		if fs.NArg() == 0 {
			break
		}

		got, args = append(got, fs.Arg(0)), fs.Args()[1:]
	}

	if len(got) != len(positional) {
		fs.Usage()
		return nil, fmt.Errorf("%w: expected %d arguments, got %d", errUsage, len(positional), len(got))
	}

	return got, nil
}

func setup(ctx context.Context, args []string, create bool) error {
	name := "connect"
	if create {
		name = "init"
	}

	var (
		dst    repo.SFTP
		accept string
	)

	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&dst.Host, "host", "", "SFTP server name")
	fs.IntVar(&dst.Port, "port", 22, "SFTP server port")
	fs.StringVar(&dst.User, "user", "", "SFTP user")
	fs.StringVar(&dst.KeyFile, "key", "", "private SSH key file")
	fs.StringVar(&dst.Path, "path", "", "absolute folder on the server")
	fs.StringVar(&accept, "accept-host-keys", "", "comma-separated fingerprints of all the server's host keys, instead of being asked")

	if _, err := parse(fs, args); err != nil {
		return err
	}

	if dst.Host == "" || dst.User == "" || dst.KeyFile == "" || !strings.HasPrefix(dst.Path, "/") {
		fs.Usage()
		return fmt.Errorf("%w: -host, -user, -key and an absolute -path are required", errUsage)
	}

	var err error
	if dst.KeyFile, err = filepath.Abs(dst.KeyFile); err != nil {
		return err
	}

	local, err := config.Local()
	if err != nil {
		return err
	}

	// Never silently redirect an existing setup to a different repository.
	if _, err := os.Stat(local.ConfigFile); err == nil {
		return fmt.Errorf("a repository is already set up here; delete %s first to replace it", local.ConfigFile)
	}

	if dst.HostKeys, err = confirmHostKeys(ctx, dst, accept); err != nil {
		return err
	}

	password, err := readPassword(create)
	if err != nil {
		return err
	}

	if err := config.Protect(); err != nil {
		return err
	}

	if !create {
		if err := repo.Connect(ctx, dst, local, password); err != nil {
			return err
		}

		fmt.Println("Connected.")
		informService(ctx, password)

		return nil
	}

	if err := repo.Create(ctx, dst, local, password); err != nil {
		return err
	}

	fmt.Print("Repository created.\n\nWRITE DOWN THE REPOSITORY PASSWORD and keep it somewhere other than this\ncomputer. Without it nobody can restore your backups, and it cannot be reset.\n")
	informService(ctx, password)

	return nil
}

func confirmHostKeys(ctx context.Context, dst repo.SFTP, accept string) ([]string, error) {
	found, err := repo.ScanHostKeys(ctx, dst.Host, dst.Port)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(found))
	accepted := strings.Split(accept, ",")

	fmt.Printf("Host keys of %s:\n", dst.Host)

	for _, k := range found {
		kind, _, _ := strings.Cut(k.Key, " ")
		fmt.Printf("  %-20s %s\n", kind, k.Fingerprint)

		if accept != "" && !slices.Contains(accepted, k.Fingerprint) {
			return nil, fmt.Errorf("host key %s is not among the accepted fingerprints", k.Fingerprint)
		}

		keys = append(keys, k.Key)
	}

	if accept != "" {
		return keys, nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil, errors.New("check these fingerprints, then pass them with -accept-host-keys")
	}

	fmt.Print("Do these match the server's own fingerprints? Type yes to trust it: ")

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(line) != "yes" {
		return nil, errors.New("server not trusted; nothing was changed")
	}

	return keys, nil
}

func readPassword(confirm bool) (string, error) {
	if p := os.Getenv("SHADOWVAULT_PASSWORD"); p != "" {
		return p, nil
	}

	in := int(os.Stdin.Fd())
	if !term.IsTerminal(in) {
		return "", errors.New("set SHADOWVAULT_PASSWORD, or run in a terminal to be asked")
	}

	ask := func(prompt string) (string, error) {
		fmt.Fprint(os.Stderr, prompt)

		b, err := term.ReadPassword(in)

		fmt.Fprintln(os.Stderr)

		return string(b), err
	}

	p, err := ask("Repository password: ")
	if err != nil || !confirm {
		return p, err
	}

	again, err := ask("Repeat password: ")
	if err != nil {
		return "", err
	}

	if p != again {
		return "", errors.New("the passwords do not match")
	}

	return p, nil
}

type opener func(context.Context, repo.Local, string) (*repo.Repo, error)

func withRepo(ctx context.Context, open opener, f func(*repo.Repo) error) error {
	local, err := config.Existing()
	if err != nil {
		return err
	}

	password, err := readPassword(false)
	if err != nil {
		return err
	}

	r, err := open(ctx, local, password)
	if err != nil {
		return err
	}

	err = f(r)

	return errors.Join(err, r.Close(context.WithoutCancel(ctx)))
}

func backup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	quiet := fs.Bool("quiet", false, "do not show progress")
	system := fs.Bool("system-image", false, "instead of a path, back up the whole disk that Windows starts from (experimental)")

	positional := []string{"path"}
	if slices.Contains(args, "-system-image") || slices.Contains(args, "--system-image") {
		positional = nil
	}

	paths, err := parse(fs, args, positional...)
	if err != nil {
		return err
	}

	if *system {
		paths = []string{image.System}
	}

	progress := func(p repo.Progress) {
		files := fmt.Sprintf("%d files, ", p.Files)
		if *system {
			files = ""
		}

		fmt.Fprintf(os.Stderr, "\r%s%s read, %s uploaded   ", files, size(p.Bytes), size(p.Uploaded))
	}

	if *quiet || !term.IsTerminal(int(os.Stderr.Fd())) {
		progress = nil
	}

	return withRepo(ctx, repo.Open, func(r *repo.Repo) error {
		s, err := r.Backup(ctx, paths[0], progress)
		if progress != nil {
			fmt.Fprintln(os.Stderr)
		}

		if err != nil {
			return err
		}

		what := fmt.Sprintf("%d files", s.Files)
		if s.Image {
			what = "system image"
		}

		fmt.Printf("Snapshot %s: %s, %s, %s uploaded in %s\n", s.ID, what, size(s.Bytes), size(s.Uploaded), s.End.Sub(s.Start).Round(time.Second))

		for _, n := range s.Notes {
			fmt.Println("Note:", n)
		}

		return printProblems("not fully backed up", s.Problems)
	})
}

func printProblems(what string, problems []repo.Problem) error {
	if len(problems) == 0 {
		return nil
	}

	fmt.Printf("%d items %s:\n", len(problems), what)

	for _, p := range problems {
		fmt.Printf("  %s: %s\n", p.Path, p.Error)
	}

	return errProblems
}

func snapshots(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshots", flag.ContinueOnError)
	skipped := fs.Bool("skipped", false, "list the items each snapshot skipped")

	if _, err := parse(fs, args); err != nil {
		return err
	}

	return withRepo(ctx, repo.Open, func(r *repo.Repo) error {
		list, err := r.Snapshots(ctx)
		if err != nil {
			return err
		}

		if len(list) == 0 {
			fmt.Println("No snapshots.")
		}

		for _, s := range list {
			printSnapshot(s)

			if !*skipped {
				continue
			}

			for _, n := range s.Notes {
				fmt.Println("    Note:", n)
			}

			for _, p := range s.Problems {
				fmt.Printf("    %s: %s\n", p.Path, p.Error)
			}

			if more := s.ProblemCount - len(s.Problems); more > 0 {
				fmt.Printf("    and %d more\n", more)
			}
		}

		return nil
	})
}

func printSnapshot(s repo.Snapshot) {
	note := ""
	if s.ProblemCount > 0 {
		note = fmt.Sprintf("  [%d skipped]", s.ProblemCount)
	}

	fmt.Printf("%s  %s  %9s  %s:%s%s\n", s.ID, s.Start.Local().Format("2006-01-02 15:04:05"), size(s.Bytes), s.Host, s.Source, note)
}

func restore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	sub := fs.String("path", "", "restore only this file or folder within the snapshot; for a system image, such as C:\\Users\\me\\Documents")

	pos, err := parse(fs, args, "snapshot", "target")
	if err != nil {
		return err
	}

	return withRepo(ctx, repo.Open, func(r *repo.Repo) error {
		problems, err := r.Restore(ctx, pos[0], *sub, pos[1], nil)
		if err != nil {
			return err
		}

		fmt.Println("Restored to", pos[1])

		return printProblems("were not restored, or without all of their permissions, attributes or streams", problems)
	})
}

func recoveryFile(ctx context.Context, args []string) error {
	pos, err := parse(flag.NewFlagSet("recovery-file", flag.ContinueOnError), args, "file"+repo.RecoveryExt)
	if err != nil {
		return err
	}

	name := pos[0]
	if !strings.EqualFold(filepath.Ext(name), repo.RecoveryExt) {
		name += repo.RecoveryExt // shadowvault-recovery looks for these
	}

	local, err := config.Existing()
	if err != nil {
		return err
	}

	password, err := readPassword(false)
	if err != nil {
		return err
	}

	dst, err := repo.Destination(local)
	if err != nil {
		return err
	}

	r, err := repo.Open(ctx, local, password) // checks the password
	if err != nil {
		return err
	}

	if err := r.Close(ctx); err != nil {
		return err
	}

	data, err := repo.NewRecoveryFile(dst, password)
	if err != nil {
		return err
	}

	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}

	fmt.Printf("Saved %s.\nKeep it somewhere other than this computer. Together with the repository password\nit gives full access to your backups; without the password it is of no use.\n", name)

	return nil
}

func retention(ctx context.Context, args []string) error {
	var p repo.Retention

	rules := map[string]*int{
		"last": &p.Last, "hourly": &p.Hourly, "daily": &p.Daily, "weekly": &p.Weekly, "monthly": &p.Monthly, "yearly": &p.Yearly,
	}

	given := map[string]int{}

	fs := flag.NewFlagSet("retention", flag.ContinueOnError)
	for name := range rules {
		fs.Func(name, "how many "+name+" snapshots to keep; unchanged if omitted", func(s string) error {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 {
				return errors.New("must be a number, 0 or more")
			}

			given[name] = n

			return nil
		})
	}

	if _, err := parse(fs, args); err != nil {
		return err
	}

	return withRepo(ctx, repo.Open, func(r *repo.Repo) error {
		var err error
		if p, err = r.Retention(ctx); err != nil {
			return err
		}

		for name, n := range given {
			*rules[name] = n
		}

		if len(given) > 0 {
			if err := r.SetRetention(ctx, p); err != nil {
				return err
			}
		}

		fmt.Printf("Keep: last %d, hourly %d, daily %d, weekly %d, monthly %d, yearly %d\n", p.Last, p.Hourly, p.Daily, p.Weekly, p.Monthly, p.Yearly)

		return nil
	})
}

func prune(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "only show what would be deleted")

	if _, err := parse(fs, args); err != nil {
		return err
	}

	return withRepo(ctx, repo.Open, func(r *repo.Repo) error {
		res, err := r.Prune(ctx, *dry)

		verb := "Deleted"
		if *dry {
			verb = "Would delete"
		}

		if err == nil || len(res.Expired) > 0 {
			fmt.Printf("%s %d snapshots\n", verb, len(res.Expired))
		}

		for _, s := range res.Expired {
			printSnapshot(s)
		}

		if res.CleanupOwner != "" {
			fmt.Printf("Space is freed only when %s runs prune.\n", res.CleanupOwner)
		}

		return err
	})
}

func verify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	full := fs.Bool("full", false, "download and check all data, which is as slow as a full restore")

	if _, err := parse(fs, args); err != nil {
		return err
	}

	open := repo.Open
	if *full {
		open = repo.OpenUncached
	}

	return withRepo(ctx, open, func(r *repo.Repo) error {
		res, err := r.Verify(ctx, *full)
		if err != nil {
			return err
		}

		fmt.Printf("Checked %d snapshots, %d objects, %s downloaded\n", res.Snapshots, res.Objects, size(res.BytesRead))

		for _, e := range res.Errors {
			fmt.Println("  DAMAGED:", e)
		}

		if len(res.Errors) > 0 {
			return fmt.Errorf("the repository is damaged: %d errors", len(res.Errors))
		}

		fmt.Println("No problems found.")

		return nil
	})
}

func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	v, i := float64(n)/unit, 0
	for v >= unit && i < 4 {
		v, i = v/unit, i+1
	}

	return fmt.Sprintf("%.1f %ciB", v, "KMGTP"[i])
}
