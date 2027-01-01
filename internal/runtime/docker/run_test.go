package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// frame is data as the engine multiplexes it: stream 1 is stdout, 2 stderr.
func frame(stream byte, data string) string {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(data)))
	return string(header) + data
}

// runDaemon returns a daemon that answers the calls of RunContainer: logs,
// then one of states per inspection, the last one from then on.
func runDaemon(logs string, states ...string) *fakeDaemon {
	d := &fakeDaemon{}
	d.other = func(w http.ResponseWriter, method, path string) bool {
		switch method + " " + path {
		case "POST containers/c1/start":
			d.record("start")
			w.WriteHeader(http.StatusNoContent)
		case "GET containers/c1/logs":
			d.record("logs")
			w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
			fmt.Fprint(w, logs)
		case "GET containers/c1/json":
			d.record("inspect")
			state := states[0]
			if len(states) > 1 {
				states = states[1:]
			}
			fmt.Fprintf(w, `{"Id":"c1","Name":"/job","State":%s}`, state)
		default:
			return false
		}
		return true
	}
	return d
}

const (
	stateRunning = `{"Status":"running","ExitCode":0}`
	stateExited  = `{"Status":"exited","ExitCode":3}`
)

// The logs may end just before the engine records the exit.
func TestRunContainerWaitsForTheExitCode(t *testing.T) {
	d := runDaemon(frame(1, "out\n")+frame(2, "err\n")+frame(1, "more\n"), stateRunning, stateExited)
	var stdout, stderr bytes.Buffer
	code, err := d.engine(t).RunContainer(context.Background(), "c1", &stdout, &stderr)
	if err != nil || code != 3 {
		t.Fatalf("code = %d, %v", code, err)
	}
	if stdout.String() != "out\nmore\n" || stderr.String() != "err\n" {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	if want := []string{"start", "logs", "inspect", "inspect"}; !slices.Equal(d.calls, want) {
		t.Errorf("calls = %q, want %q", d.calls, want)
	}
}

// A container that is neither running nor exited has no exit code: 0 would
// be a success nobody saw.
func TestRunContainerWithoutAnExitCodeFails(t *testing.T) {
	d := runDaemon("", `{"Status":"dead","ExitCode":0}`)
	if code, err := d.engine(t).RunContainer(context.Background(), "c1", nil, nil); err == nil || !strings.Contains(err.Error(), "exit code") {
		t.Fatalf("code = %d, %v", code, err)
	}
}

func TestRunContainerCancelledWhileItWaits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := runDaemon("", stateRunning)
	answer := d.other
	d.other = func(w http.ResponseWriter, method, path string) bool {
		if strings.HasSuffix(path, "/json") {
			// Once the answer is read: between two inspections.
			time.AfterFunc(exitPoll/5, cancel)
		}
		return answer(w, method, path)
	}
	if _, err := d.engine(t).RunContainer(ctx, "c1", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
}

func TestInspectContainerExitCode(t *testing.T) {
	for state, want := range map[string]string{
		stateExited:                          "exited 3",
		`{"Status":"exited","ExitCode":0}`:   "exited 0",
		stateRunning:                         "running unknown",
		`{"Status":"created","ExitCode":0}`:  "created unknown",
		`{"Status":"dead","ExitCode":137}`:   "other unknown",
		`{"Status":"paused","ExitCode":137}`: "other unknown",
	} {
		info, err := runDaemon("", state).engine(t).InspectContainer(context.Background(), "c1")
		if err != nil {
			t.Fatal(err)
		}
		code := "unknown"
		if info.ExitCode != nil {
			code = fmt.Sprint(*info.ExitCode)
		}
		if got := string(info.State) + " " + code; got != want {
			t.Errorf("%s: %s, want %s", state, got, want)
		}
	}
}
