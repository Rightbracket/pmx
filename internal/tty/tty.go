// Package tty prompts a person at a real terminal. Access codes and the admin
// passphrase are only ever accepted this way or, for codes, from the sources
// DESIGN.md §7.3 lists.
package tty

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// ErrNotInteractive is returned when a prompt is needed but there is no TTY.
var ErrNotInteractive = errors.New("not an interactive terminal")

// Prompter asks the person at the terminal for input.
type Prompter interface {
	// Interactive reports whether stdin and stderr are both terminals.
	Interactive() bool
	// Secret reads a line without echo.
	Secret(prompt string) (string, error)
	// Line reads a visible line.
	Line(prompt string) (string, error)
}

// Terminal is the real Prompter. Prompts go to stderr so stdout stays clean.
type Terminal struct{}

func (Terminal) Interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

func (t Terminal) Secret(prompt string) (string, error) {
	if !t.Interactive() {
		return "", ErrNotInteractive
	}
	fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return string(b), err
}

func (t Terminal) Line(prompt string) (string, error) {
	if !t.Interactive() {
		return "", ErrNotInteractive
	}
	fmt.Fprint(os.Stderr, prompt)
	s, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && s == "" {
		return "", err
	}
	return strings.TrimRight(s, "\r\n"), nil
}

// Script is a Prompter for tests: it answers from a queue.
type Script struct {
	TTY     bool
	Answers []string
	Prompts []string
}

func (s *Script) Interactive() bool { return s.TTY }

func (s *Script) next(prompt string) (string, error) {
	if !s.TTY {
		return "", ErrNotInteractive
	}
	s.Prompts = append(s.Prompts, prompt)
	if len(s.Answers) == 0 {
		return "", errors.New("tty.Script: no answer queued for prompt " + prompt)
	}
	a := s.Answers[0]
	s.Answers = s.Answers[1:]
	return a, nil
}

func (s *Script) Secret(prompt string) (string, error) { return s.next(prompt) }
func (s *Script) Line(prompt string) (string, error)   { return s.next(prompt) }
