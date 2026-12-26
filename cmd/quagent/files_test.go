package main

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/vmfiles"
)

func TestFilesRelayForwardsToGuest(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "files.sock")
	var got vmfiles.Request
	r, err := serveFilesRelay(sock, func(raw []byte) ([]byte, error) {
		if err := json.Unmarshal(raw, &got); err != nil {
			return nil, err
		}
		resp := vmfiles.Response{Content: "hello", EOF: true, Size: 5}
		return json.Marshal(resp)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte(`{"op":"read_file","path":"/work/a.txt","offset":1,"limit":2}` + "\n")); err != nil {
		t.Fatal(err)
	}
	var resp vmfiles.Response
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error != "" || resp.Content != "hello" {
		t.Fatalf("resp = %+v", resp)
	}
	if got.Op != "read_file" || got.Path != "/work/a.txt" || got.Offset != 1 || got.Limit != 2 {
		t.Fatalf("guest received %+v", got)
	}
}

func TestFilesRelayErrors(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "files.sock")
	r, err := serveFilesRelay(sock, func([]byte) ([]byte, error) {
		return nil, errors.New("vsock failed")
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	call := func(req string) vmfiles.Response {
		t.Helper()
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write([]byte(req)); err != nil {
			t.Fatal(err)
		}
		var resp vmfiles.Response
		if err := json.NewDecoder(c).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	if resp := call("not-json\n"); resp.Error == "" {
		t.Fatal("invalid JSON must return an error response")
	}
	if resp := call(`{"op":"read_file","path":"/work/a"}` + "\n"); !strings.Contains(resp.Error, "vsock failed") {
		t.Fatalf("runner error not propagated: %+v", resp)
	}
}
