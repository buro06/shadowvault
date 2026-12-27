package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
	"golang.org/x/term"
)

// errQuit means that the user wants to stop.
var errQuit = errors.New("stopped")

// errBack means that the user wants to go back to the previous question.
var errBack = errors.New("back")

const back = "<"

var input = bufio.NewReader(os.Stdin)

func say(format string, a ...any) { fmt.Printf(format+"\n", a...) }

func title(s string) { say("\n---- %s %s\n", s, strings.Repeat("-", max(0, 70-len(s)))) }

func errorText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// ask reads a line. Ctrl+C ends the input, and < goes back.
func ask(question string) (string, error) {
	fmt.Print(question + ": ")

	s, err := input.ReadString('\n')
	if err != nil {
		return "", errQuit
	}

	return answer(strings.TrimSpace(s))
}

func answer(s string) (string, error) {
	if s == back {
		return "", errBack
	}

	return s, nil
}

// choose asks until the answer is valid. An empty answer means the preset.
func choose(question, preset string, valid func(string) error) (string, error) {
	if preset != "" {
		question += " [" + preset + "]"
	}

	for {
		s, err := ask(question)
		if err != nil {
			return "", err
		}

		if s == "" {
			s = preset
		}

		if err := valid(s); err != nil {
			say("  %v", err)
			continue
		}

		return s, nil
	}
}

func required(s string) error {
	if s == "" {
		return errors.New("this is needed")
	}

	return nil
}

func confirm(question string) (bool, error) {
	s, err := choose(question+" Type yes or no", "", func(s string) error {
		if !strings.EqualFold(s, "yes") && !strings.EqualFold(s, "no") {
			return errors.New("type yes or no")
		}

		return nil
	})

	return strings.EqualFold(s, "yes"), err
}

func secret(question string) (string, error) {
	in := int(os.Stdin.Fd())
	if !term.IsTerminal(in) {
		return ask(question)
	}

	fmt.Print(question + " (not shown): ")

	b, err := term.ReadPassword(in)

	fmt.Println()

	if err != nil {
		return "", errQuit
	}

	return answer(string(b))
}

// installer reports whether this is Windows installation or recovery media.
func installer() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\MiniNT`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}

	k.Close() //nolint:errcheck

	return true
}

// network makes sure that there is a network address.
func network(ctx context.Context) error {
	for first := true; ; first = false {
		if found := addresses(); len(found) > 0 {
			say("Connected: %s", strings.Join(found, ", "))
			return nil
		}

		if first {
			say("Starting the network...")
		}

		if installer() {
			// Installation media does this by itself, but only later on.
			exec.CommandContext(ctx, "wpeutil", "InitializeNetwork").Run() //nolint:errcheck // seen below
		}

		for range 30 {
			if len(addresses()) > 0 || ctx.Err() != nil {
				break
			}

			time.Sleep(time.Second)
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if len(addresses()) > 0 {
			continue
		}

		say("\nThis computer has no network address. Check the cable. Wi-Fi is not supported,")
		say("and some network adapters need a driver, which can be on a USB stick.")

		s, err := choose("Press Enter to look again, or type D to load a driver", "R", func(s string) error {
			if !strings.EqualFold(s, "r") && !strings.EqualFold(s, "d") {
				return errors.New("press Enter, or type D")
			}

			return nil
		})
		if err != nil && !errors.Is(err, errBack) {
			return err
		}

		if strings.EqualFold(s, "d") {
			if err := loadDriver(); err != nil && !errors.Is(err, errBack) {
				return err
			}
		}
	}
}

func addresses() (found []string) {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}

	for _, i := range all {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}

		list, err := i.Addrs()
		if err != nil {
			continue
		}

		for _, a := range list {
			// Not the ones that a computer gives itself without a network.
			if ip, ok := a.(*net.IPNet); ok && ip.IP.IsGlobalUnicast() && ip.IP.To4() != nil {
				found = append(found, ip.IP.String())
			}
		}
	}

	return found
}

// loadDriver adds a driver to this running installation media only.
func loadDriver() error {
	name, err := choose(`Full name of the driver's .inf file, such as E:\net\driver.inf`, "", func(s string) error {
		if s = unquote(s); !strings.EqualFold(s[max(0, len(s)-4):], ".inf") {
			return errors.New("the name must end in .inf")
		}

		_, err := os.Stat(unquote(s))

		return err
	})
	if err != nil {
		return err
	}

	name = unquote(name)

	if !installer() {
		say("Drivers can only be loaded on installation media.")
		return nil
	}

	out, err := exec.Command("drvload", name).CombinedOutput()
	say("%s", strings.TrimSpace(string(out)))

	if err != nil {
		say("The driver was not loaded: %v", err)
	}

	time.Sleep(3 * time.Second) // for the device to appear

	return nil
}

// unquote allows names of files to be typed with quotes.
func unquote(s string) string { return strings.Trim(s, `"`) }
