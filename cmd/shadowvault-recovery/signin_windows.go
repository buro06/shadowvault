package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"shadowvault/internal/repo"
)

// signIn holds the answers given so far, which are offered again after a mistake.
type signIn struct {
	dst     repo.SFTP
	trusted []string // host keys that the user confirmed
	step    int      // of the typed details; 0 until they were used
}

// The questions about a server. A mistake leads back to one of them.
const (
	stepServer = iota
	stepUser
	stepLogin
	stepFolder
	stepPassword
)

func (in *signIn) open(ctx context.Context) (*repo.Repo, error) {
	title("Backup server")

	for {
		r, err := in.try(ctx)
		if err == nil || ctx.Err() != nil || !errors.Is(err, errBack) {
			return r, err
		}

		in.step = stepServer
	}
}

// try returns errBack to begin with the first question again.
func (in *signIn) try(ctx context.Context) (*repo.Repo, error) {
	if in.step == stepServer {
		files := recoveryFiles()

		say("\n1. Use a recovery file")
		say("2. Type the server's details")

		preset := "1"
		if len(files) == 0 {
			preset = "2"
		}

		way, err := choose("Your choice", preset, func(s string) error {
			if s != "1" && s != "2" {
				return errors.New("type 1 or 2")
			}

			return nil
		})
		if err != nil {
			return nil, err
		}

		if way == "1" {
			return fromFile(ctx, files)
		}
	}

	return in.typed(ctx)
}

func connect(ctx context.Context, dst repo.SFTP, password string) (*repo.Repo, error) {
	say("\nConnecting to %s...", dst.Host)
	return repo.OpenOnce(ctx, dst, password)
}

// ---- Recovery file ----------------------------------------------------------

// recoveryFiles looks at the top of every drive and next to the program.
func recoveryFiles() (found []string) {
	folders := []string{}
	for d := 'A'; d <= 'Z'; d++ {
		folders = append(folders, string(d)+`:\`)
	}

	if exe, err := os.Executable(); err == nil && !slices.Contains(folders, filepath.Dir(exe)) {
		folders = append(folders, filepath.Dir(exe))
	}

	for _, f := range folders {
		entries, err := os.ReadDir(f)
		if err != nil {
			continue
		}

		for _, e := range entries {
			if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), repo.RecoveryExt) {
				found = append(found, filepath.Join(f, e.Name()))
			}
		}
	}

	return found
}

func fromFile(ctx context.Context, files []string) (*repo.Repo, error) {
	for {
		say("")

		if len(files) == 0 {
			say("No recovery file was found at the top of any drive.")
		}

		for i, f := range files {
			say("  %d. %s", i+1, f)
		}

		data, err := chooseFile(files)
		if err != nil {
			return nil, err
		}

		r, err := openFile(ctx, data)
		if err == nil || ctx.Err() != nil || !errors.Is(err, errBack) {
			return r, err
		}
	}
}

func chooseFile(files []string) (data []byte, err error) {
	preset := ""
	if len(files) > 0 {
		preset = "1"
	}

	_, err = choose("Number of the recovery file, or its full name", preset, func(s string) (err error) {
		if s == "" {
			return errors.New("this is needed; < goes back")
		}

		name := unquote(s)
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(files) {
			name = files[n-1]
		}

		data, err = os.ReadFile(name)

		return err
	})

	return data, err
}

// openFile returns errBack to choose another file.
func openFile(ctx context.Context, data []byte) (*repo.Repo, error) {
	var (
		dst     repo.SFTP
		problem error // with the file itself
	)

	password, err := chooseSecret("Repository password", func(s string) error {
		dst, problem = repo.ReadRecoveryFile(data, s)
		if errors.Is(problem, repo.ErrWrongPassword) {
			return errors.New("that is not the password of this file; try again, or < for another file")
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if problem != nil {
		say("  %v", problem)
		return nil, errBack
	}

	for {
		r, err := connect(ctx, dst, password)
		if err == nil || ctx.Err() != nil {
			return r, err
		}

		say("\nThat did not work: %v", err)

		switch {
		case errors.Is(err, repo.ErrHostKeyMismatch):
			say("The server is not the one that the file was made for, or its keys were changed.")
		case errors.Is(err, repo.ErrLogin):
			say("The key in the file is no longer accepted. You can type the server's details instead.")
		}

		again, err := confirm("Try again?")
		if err != nil {
			return nil, err
		}

		if !again {
			return nil, errBack
		}
	}
}

// ---- Typed details ----------------------------------------------------------

// again is the question to go to after a mistake.
type again int

func (a again) Error() string { return fmt.Sprintf("go to question %d", int(a)) }

func (in *signIn) typed(ctx context.Context) (r *repo.Repo, err error) {
	steps := []func() error{
		stepServer: func() error { return in.server(ctx) },
		stepUser: func() (err error) {
			in.dst.User, err = choose("User name on the server", in.dst.User, required)
			return err
		},
		stepLogin:    func() error { return in.login(ctx) },
		stepFolder:   func() error { return in.folder(ctx) },
		stepPassword: func() error { r, err = in.password(ctx); return err },
	}

	for i := in.step; ; {
		err := steps[i]()
		to := again(0)

		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.As(err, &to):
			i = int(to)
		case errors.Is(err, errBack) && i > 0:
			i--
		case err != nil:
			return nil, err
		case i == stepPassword:
			in.step = stepFolder // where to look for another repository
			return r, nil
		default:
			i++
		}
	}
}

func (in *signIn) server(ctx context.Context) error {
	host, err := choose("\nServer name or address", in.dst.Host, required)
	if err != nil {
		return err
	}

	port := "22"
	if in.dst.Port != 0 {
		port = strconv.Itoa(in.dst.Port)
	}

	port, err = choose("Port", port, func(s string) error {
		if n, err := strconv.Atoi(s); err != nil || n < 1 || n > 65535 {
			return errors.New("type a number from 1 to 65535")
		}

		return nil
	})
	in.dst.Host = host

	if errors.Is(err, errBack) {
		return again(stepServer)
	}

	if err != nil {
		return err
	}

	in.dst.Port, _ = strconv.Atoi(port) //nolint:errcheck // checked above

	say("\nLooking for %s...", host)

	keys, err := repo.ScanHostKeys(ctx, host, in.dst.Port)
	if err != nil {
		say("The server was not reached: %v", err)
		say("Check its name and port.")

		return again(stepServer)
	}

	in.dst.HostKeys = nil
	for _, k := range keys {
		in.dst.HostKeys = append(in.dst.HostKeys, k.Key)
	}

	if slices.Equal(in.dst.HostKeys, in.trusted) {
		return nil
	}

	say("The server identifies itself with these keys:")

	for _, k := range keys {
		kind, _, _ := strings.Cut(k.Key, " ")
		say("  %-20s %s", kind, k.Fingerprint)
	}

	say("If they are not your server's, someone may be trying to get your password.")

	trusted, err := confirm("Is this your server?")
	if errors.Is(err, errBack) || err == nil && !trusted {
		return again(stepServer)
	}

	if err == nil {
		in.trusted = in.dst.HostKeys
	}

	return err
}

func (in *signIn) login(ctx context.Context) (err error) {
	what := "password"
	in.dst.Key = ""

	if in.dst.Password, err = secret("SSH password, or only Enter to use a key file"); err != nil {
		return err
	}

	if in.dst.Password == "" {
		what = "key"

		if in.dst.Key, err = keyFile(); errors.Is(err, errBack) {
			return again(stepLogin)
		} else if err != nil {
			return err
		}
	}

	err = in.dst.Check(ctx)

	switch {
	case err == nil:
		say("Signed in.")
		return nil
	case errors.Is(err, repo.ErrLogin):
		say("  the server did not accept this user name and %s; try again", what)
		return again(stepUser)
	default:
		say("Signing in did not work: %v", err)
		return again(stepServer)
	}
}

func keyFile() (key string, err error) {
	for {
		name := ""

		_, err = choose(`Private SSH key file, such as E:\id_ed25519`, "", func(s string) (err error) {
			if s == "" {
				return errors.New("this is needed; < goes back")
			}

			name = unquote(s)
			if key, err = repo.LoadKey(name, ""); errors.Is(err, repo.ErrPassphrase) {
				return nil
			}

			return err
		})
		if err != nil || key != "" {
			return key, err
		}

		_, err = chooseSecret("Passphrase of the key", func(s string) (err error) {
			if key, err = repo.LoadKey(name, s); errors.Is(err, repo.ErrPassphrase) {
				return errors.New("that is not its passphrase")
			}

			return err
		})
		if !errors.Is(err, errBack) {
			return key, err
		}
	}
}

func chooseSecret(question string, valid func(string) error) (string, error) {
	for {
		s, err := secret(question)
		if err != nil {
			return "", err
		}

		if s == "" {
			err = errors.New("this is needed; < goes back")
		} else {
			err = valid(s)
		}

		if err == nil {
			return s, nil
		}

		say("  %v", err)
	}
}

const shownFolders = 30

// folder lets the user walk through the server's folders, or type one.
func (in *signIn) folder(ctx context.Context) error {
	start := in.dst.Path
	if start != "" {
		start = path.Dir(start)
	}

	now, err := in.dst.Browse(ctx, start)
	if err != nil {
		say("The server's folders cannot be listed: %v", err)
		now = repo.Listing{Path: "/"}
	}

	for {
		preset := showFolders(now)

		s, err := choose("Number of the folder, U for the one above, or a full path", preset, required)
		if err != nil {
			return err
		}

		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(now.Folders) {
			s = now.Folders[n-1].Name
		} else if strings.EqualFold(s, "u") {
			s = ".."
		}

		if !path.IsAbs(s) {
			s = path.Join(now.Path, s)
		}

		next, err := in.dst.Browse(ctx, s)

		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, os.ErrNotExist):
			say("  there is no folder %s; check the spelling, including capitals", s)
		case err != nil:
			say("  %s cannot be opened: %v", s, err)
		case next.Repository:
			in.dst.Path = next.Path
			return nil
		default:
			now = next
		}
	}
}

// showFolders returns the answer to suggest: the only repository, if there is one.
func showFolders(l repo.Listing) (preset string) {
	say("\nWhich folder holds the backups? These are in %s:", l.Path)

	if l.Repository {
		say("  This folder itself is a backup repository.")
		return "."
	}

	// Repositories come first.
	slices.SortStableFunc(l.Folders, func(a, b repo.Folder) int {
		switch {
		case a.Repository == b.Repository:
			return 0
		case a.Repository:
			return -1
		default:
			return 1
		}
	})

	repositories := 0

	for i, f := range l.Folders {
		note := ""
		if f.Repository {
			note = "   <- backup repository"
			repositories++
		}

		if i < shownFolders {
			say("  %2d. %s%s", i+1, f.Name, note)
		}
	}

	switch n := len(l.Folders); {
	case n == 0:
		say("  (no folders)")
	case n > shownFolders:
		say("  and %d more, which can be typed", n-shownFolders)
	}

	if repositories == 1 {
		return "1"
	}

	return ""
}

func (in *signIn) password(ctx context.Context) (*repo.Repo, error) {
	say("\nRepository: %s", in.dst.Path)

	for {
		password, err := chooseSecret("Repository password", func(string) error { return nil })
		if err != nil {
			return nil, err
		}

		r, err := connect(ctx, in.dst, password)

		switch {
		case err == nil || ctx.Err() != nil:
			return r, err
		case errors.Is(err, repo.ErrWrongPassword):
			say("  that is not the password of this repository; try again, or < for another folder")
		default:
			say("That did not work: %v", err)
		}
	}
}
