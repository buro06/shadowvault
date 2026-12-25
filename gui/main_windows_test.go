package main

import (
	"encoding/xml"
	"errors"
	"strings"
	"testing"
	"time"

	"shadowvault/internal/agent"
	"shadowvault/internal/config"
	"shadowvault/internal/control"
	"shadowvault/internal/repo"
)

func testStatus(states ...agent.JobState) control.Status {
	st := control.Status{Destination: &repo.SFTP{Host: "nas"}, HasPassword: true}
	for i, s := range states {
		id := string(rune('a' + i))
		st.Jobs = append(st.Jobs, agent.JobStatus{Job: config.Job{ID: id, Name: "job " + id}, State: s})
	}

	return st
}

func TestSummarize(t *testing.T) {
	good := agent.JobState{LastSuccess: time.Date(2026, 12, 25, 9, 30, 0, 0, time.Local)}
	bad := agent.JobState{Failures: 2, Error: "no route"}

	running := testStatus(good, bad)
	running.Running = &agent.Running{JobID: "a"}

	restoring := testStatus(good)
	restoring.Restore = &control.RestoreStatus{Running: true}

	noPassword := testStatus(good)
	noPassword.HasPassword = false

	for _, c := range []struct {
		name string
		st   control.Status
		err  error
		want level
		text string
	}{
		{"service stopped", control.Status{}, errors.New("x"), failing, "not running"},
		{"new", control.Status{}, nil, off, "not set up"},
		{"no jobs", testStatus(), nil, off, "no backups"},
		{"never run", testStatus(agent.JobState{}), nil, fine, "nothing backed up yet"},
		{"good", testStatus(good), nil, fine, "Fri 25 Dec 09:30"},
		{"one of two fails", testStatus(good, bad), nil, failing, "job b"},
		{"running", running, nil, busy, "job a"},
		{"restoring", restoring, nil, busy, "restoring"},
		{"no password", noPassword, nil, failing, "password"},
	} {
		if got := summarize(c.st, c.err); got.level != c.want || !strings.Contains(got.text, c.text) || got.icon() == nil {
			t.Errorf("%s: %+v, want level %d and %q", c.name, got, c.want, c.text)
		}
	}
}

func TestNewFailures(t *testing.T) {
	known := map[string]time.Time{}
	at := func(minute int, failures int) control.Status {
		return testStatus(agent.JobState{LastEnd: time.Date(2026, 12, 25, 9, minute, 0, 0, time.UTC), Failures: failures, Error: "no route"})
	}

	for i, c := range []struct {
		st   control.Status
		want int
	}{
		{at(1, 0), 0},
		{at(2, 1), 1}, // starts failing
		{at(2, 1), 0}, // the same run
		{at(3, 2), 0}, // still failing
		{at(4, 0), 0}, // works again
		{at(5, 1), 1}, // fails anew
	} {
		if got := newFailures(c.st, known); len(got) != c.want {
			t.Errorf("step %d: %v, want %d", i, got, c.want)
		}
	}
}

func TestTaskXML(t *testing.T) {
	var task struct {
		Command string `xml:"Actions>Exec>Command"`
		Level   string `xml:"Principals>Principal>RunLevel"`
	}

	// The declared encoding is for the file; the decoder is given UTF-8.
	text := strings.Replace(taskXML("S-1-5-21-1", `C:\A & B\ü.exe`), "UTF-16", "UTF-8", 1)
	if err := xml.Unmarshal([]byte(text), &task); err != nil {
		t.Fatal(err)
	}

	if task.Command != `C:\A & B\ü.exe` || task.Level != "HighestAvailable" {
		t.Errorf("%+v", task)
	}
}
