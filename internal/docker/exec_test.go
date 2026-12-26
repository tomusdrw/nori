package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/client"
)

func dockerFrame(stream byte, payload string) []byte {
	var h [8]byte
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h[:], payload...)
}

func TestDemuxStreamsBounded(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(dockerFrame(1, "out1"))
	stream.Write(dockerFrame(2, "err1"))
	stream.Write(dockerFrame(1, "out2"))
	stream.Write(dockerFrame(2, "err2"))

	stdout, outVis, stderr, errVis, trunc, err := DemuxStreamsBounded(bytes.NewReader(stream.Bytes()), 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if trunc || stdout != "out1out2" || stderr != "err1err2" || outVis != 8 || errVis != 8 {
		t.Fatalf("unexpected result: stdout=%q(%d) stderr=%q(%d) trunc=%t", stdout, outVis, stderr, errVis, trunc)
	}

	// Combined budget of 6 bytes: "out1" (4) + "er" (2), with lookahead 3 per stream.
	stdout, outVis, stderr, errVis, trunc, err = DemuxStreamsBounded(bytes.NewReader(stream.Bytes()), 6, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !trunc {
		t.Fatal("expected truncation")
	}
	if outVis != 4 || stdout != "out1out" {
		t.Fatalf("stdout=%q vis=%d, want %q vis=4", stdout, outVis, "out1out")
	}
	if errVis != 2 || stderr != "err1e" {
		t.Fatalf("stderr=%q vis=%d, want %q vis=2", stderr, errVis, "err1e")
	}

	// Secret crossing truncation boundary is retained past visible length.
	var secretStream bytes.Buffer
	secretStream.Write(dockerFrame(1, "abSECRETxy"))
	stdout, outVis, stderr, errVis, trunc, err = DemuxStreamsBounded(&secretStream, 4, 6)
	if err != nil || !trunc || stderr != "" || errVis != 0 {
		t.Fatalf("unexpected boundary result: stderr=%q(%d) trunc=%t err=%v", stderr, errVis, trunc, err)
	}
	if outVis != 4 || stdout != "abSECRETxy" {
		t.Fatalf("boundary stdout=%q vis=%d", stdout, outVis)
	}
}

func TestDemuxStreamsBoundedErrors(t *testing.T) {
	// Untrusted huge frame length must not allocate and must fail cleanly on EOF.
	var huge [8]byte
	huge[0] = 1
	binary.BigEndian.PutUint32(huge[4:], ^uint32(0))
	if _, _, _, _, trunc, err := DemuxStreamsBounded(bytes.NewReader(append(huge[:], "abc"...)), 2, 1); !trunc || !errors.Is(err, io.EOF) {
		t.Fatalf("huge frame: trunc=%t err=%v, want trunc=true EOF", trunc, err)
	}

	if _, _, _, _, _, err := DemuxStreamsBounded(bytes.NewReader(dockerFrame(3, "boom")), 10, 5); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("systemerr: got %v", err)
	}

	bad := []byte{4, 0, 0, 0, 0, 0, 0, 0}
	if _, _, _, _, _, err := DemuxStreamsBounded(bytes.NewReader(bad), 10, 5); err == nil {
		t.Fatal("accepted invalid stream header")
	}

	badReserved := []byte{1, 1, 0, 0, 0, 0, 0, 0}
	if _, _, _, _, _, err := DemuxStreamsBounded(bytes.NewReader(badReserved), 10, 5); err == nil {
		t.Fatal("accepted non-zero reserved header bytes")
	}
}

func TestRealClientInspectExecAndOneShot(t *testing.T) {
	var mu sync.Mutex
	var events []string
	var execCreateBody map[string]any
	var oneShotCreateBody map[string]any
	var killedSignal string

	writeHijack := func(w http.ResponseWriter, payload []byte, hang bool) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		if len(payload) > 0 {
			_, _ = buf.Write(payload)
		}
		_ = buf.Flush()
		if hang {
			// Hold the stream open until the client closes on timeout.
			var tmp [1]byte
			_, _ = conn.Read(tmp[:])
		}
	}

	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	hangMode := false
	waitEmptyErr := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/web-1/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     "1234567890abcdef1234567890abcdef",
				"Name":   "/web-1",
				"State":  map[string]any{"Status": "running", "Running": true, "Paused": false, "Restarting": false},
				"Config": map[string]any{"User": "appuser", "Labels": map[string]string{"nori.service": "api"}},
			})
		case strings.HasSuffix(path, "/containers/paused-1/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     "paused-id",
				"Name":   "/paused-1",
				"State":  map[string]any{"Status": "paused", "Running": true, "Paused": true},
				"Config": map[string]any{"Labels": map[string]string{"nori.service": "api"}},
			})
		case strings.HasSuffix(path, "/containers/missing/json"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
		case strings.HasSuffix(path, "/containers/1234567890abcdef1234567890abcdef/exec"):
			record("exec-create")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			execCreateBody = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-1"})
		case strings.HasSuffix(path, "/exec/exec-1/start"):
			record("exec-start")
			mu.Lock()
			hang := hangMode
			mu.Unlock()
			var out bytes.Buffer
			out.Write(dockerFrame(1, "hello\n"))
			out.Write(dockerFrame(2, "warn\n"))
			writeHijack(w, out.Bytes(), hang)
		case strings.HasSuffix(path, "/exec/exec-1/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": 7})
		case strings.HasSuffix(path, "/images/local:1/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:local", "Config": map[string]any{"Volumes": map[string]any{}}})
		case strings.HasSuffix(path, "/images/withvol:1/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:withvol", "Config": map[string]any{"Volumes": map[string]any{"/var/lib/postgresql/data": map[string]any{}}}})
		case strings.HasSuffix(path, "/images/absent:1/json"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such image"})
		case strings.HasSuffix(path, "/images/err:1/json"):
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "boom"})
		case strings.HasSuffix(path, "/containers/create"):
			record("oneshot-create")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			oneShotCreateBody = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "os-1"})
		case strings.HasSuffix(path, "/containers/os-1/attach"):
			record("oneshot-attach")
			mu.Lock()
			hang := hangMode
			mu.Unlock()
			var out bytes.Buffer
			out.Write(dockerFrame(1, "oneshot-out\n"))
			out.Write(dockerFrame(2, "oneshot-err\n"))
			writeHijack(w, out.Bytes(), hang)
		case strings.HasSuffix(path, "/containers/os-1/start"):
			record("oneshot-start")
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(path, "/containers/os-1/wait"):
			record("oneshot-wait")
			mu.Lock()
			hang := hangMode
			emptyErr := waitEmptyErr
			mu.Unlock()
			if hang {
				<-r.Context().Done()
				return
			}
			if emptyErr {
				_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": 0, "Error": map[string]any{"Message": ""}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": 3})
		case strings.HasSuffix(path, "/containers/os-1/kill"):
			record("oneshot-kill")
			mu.Lock()
			killedSignal = r.URL.Query().Get("signal")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(path, "/containers/os-1"):
			record("oneshot-remove:" + r.URL.Query().Get("force") + ":" + r.URL.Query().Get("v"))
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Docker API request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	dk := &realClient{cli: cli}
	ctx := context.Background()

	target, err := dk.InspectContainerForExec(ctx, "web-1")
	if err != nil {
		t.Fatal(err)
	}
	if target.Name != "web-1" || target.User != "appuser" || !target.Running || target.Labels["nori.service"] != "api" {
		t.Fatalf("unexpected target: %+v", target)
	}
	paused, err := dk.InspectContainerForExec(ctx, "paused-1")
	if err != nil || paused.Running {
		t.Fatalf("paused target: %+v err=%v", paused, err)
	}
	if _, err := dk.InspectContainerForExec(ctx, "missing"); !errors.Is(err, ErrManagedNotFound) {
		t.Fatalf("missing err = %v, want ErrManagedNotFound", err)
	}

	execRes, err := dk.ExecContainer(ctx, ExecRequest{
		ContainerID: target.ID, User: target.User, Command: []string{"echo", "hi"}, OutputLimit: 1024, Lookahead: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	if execRes.ExitCode != 7 || execRes.Stdout != "hello\n" || execRes.Stderr != "warn\n" {
		t.Fatalf("execRes = %+v", execRes)
	}
	if execCreateBody["User"] != "appuser" || execCreateBody["Privileged"] != false || execCreateBody["Tty"] != false {
		t.Fatalf("execCreateBody = %+v", execCreateBody)
	}
	if env, _ := execCreateBody["Env"].([]any); len(env) != 0 {
		t.Fatalf("unexpected env injected into exec: %+v", env)
	}
	if wd, _ := execCreateBody["WorkingDir"].(string); wd != "" {
		t.Fatalf("unexpected WorkingDir: %q", wd)
	}

	if ok, err := dk.ImageExistsLocally(ctx, "local:1"); err != nil || !ok {
		t.Fatalf("local image: %t %v", ok, err)
	}
	if ok, err := dk.ImageExistsLocally(ctx, "absent:1"); err != nil || ok {
		t.Fatalf("absent image: %t %v", ok, err)
	}
	if _, err := dk.ImageExistsLocally(ctx, "err:1"); err == nil {
		t.Fatal("expected error for 500 image inspect")
	}

	events = nil
	res, err := dk.RunOneShot(ctx, OneShotRequest{
		ServiceName: "api", Image: "local:1", Command: []string{"env"}, OutputLimit: 1024, Lookahead: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.Stdout != "oneshot-out\n" || res.Stderr != "oneshot-err\n" {
		t.Fatalf("oneshot res = %+v", res)
	}
	assertOneShotHardening(t, oneShotCreateBody)
	wantOrder := []string{"oneshot-create", "oneshot-attach", "oneshot-start", "oneshot-wait", "oneshot-remove:1:1"}
	if strings.Join(events, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("events = %v, want %v", events, wantOrder)
	}

	// Image-declared VOLUME directives must be masked with read-only tmpfs.
	events = nil
	res, err = dk.RunOneShot(ctx, OneShotRequest{
		ServiceName: "api", Image: "withvol:1", Command: []string{"env"}, OutputLimit: 1024, Lookahead: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	hc, _ := oneShotCreateBody["HostConfig"].(map[string]any)
	mounts, _ := hc["Mounts"].([]any)
	if len(mounts) != 1 {
		t.Fatalf("expected 1 masked mount for image VOLUME, got %+v", mounts)
	}
	m, _ := mounts[0].(map[string]any)
	opts, _ := m["TmpfsOptions"].(map[string]any)
	if m["Type"] != "tmpfs" || m["Target"] != "/var/lib/postgresql/data" || m["ReadOnly"] != true || int64(opts["SizeBytes"].(float64)) != 1024 {
		t.Fatalf("unexpected masked volume mount: %+v", m)
	}

	// Non-nil ContainerWait error with empty Message must still fail.
	mu.Lock()
	waitEmptyErr = true
	mu.Unlock()
	if _, err := dk.RunOneShot(ctx, OneShotRequest{
		ServiceName: "api", Image: "local:1", Command: []string{"env"}, OutputLimit: 1024, Lookahead: 16,
	}); err == nil || !strings.Contains(err.Error(), "container wait failed") {
		t.Fatalf("empty wait error = %v, want container wait failed", err)
	}
	mu.Lock()
	waitEmptyErr = false
	mu.Unlock()

	// Timeout tests for both ExecContainer and RunOneShot.
	mu.Lock()
	hangMode = true
	events = nil
	killedSignal = ""
	mu.Unlock()
	tctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	if _, err := dk.ExecContainer(tctx, ExecRequest{
		ContainerID: target.ID, Command: []string{"sleep", "30"}, OutputLimit: 1024, Lookahead: 16,
	}); !errors.Is(err, ErrExecTimeout) || !strings.Contains(err.Error(), "exec process may still be running") {
		t.Fatalf("exec timeout err = %v, want ErrExecTimeout noting process may still be running", err)
	}

	tctx2, cancel2 := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel2()
	if _, err := dk.RunOneShot(tctx2, OneShotRequest{
		ServiceName: "api", Image: "local:1", Command: []string{"sleep", "30"}, OutputLimit: 1024, Lookahead: 16,
	}); !errors.Is(err, ErrExecTimeout) {
		t.Fatalf("oneshot timeout err = %v, want ErrExecTimeout", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if killedSignal != "SIGKILL" {
		t.Fatalf("killedSignal = %q, want SIGKILL", killedSignal)
	}
	if !strings.Contains(strings.Join(events, ","), "oneshot-remove:1:1") {
		t.Fatalf("timeout did not remove container and volumes: %v", events)
	}
}

func assertOneShotHardening(t *testing.T, body map[string]any) {
	t.Helper()
	if body["User"] != OneShotUser || body["NetworkDisabled"] != true {
		t.Fatalf("config hardening missing: %+v", body)
	}
	if env, _ := body["Env"].([]any); len(env) != 0 {
		t.Fatalf("unexpected env in one-shot container: %+v", env)
	}
	ep, _ := body["Entrypoint"].([]any)
	cmd, _ := body["Cmd"].([]any)
	if len(ep) != 1 || ep[0] != "env" || len(cmd) != 0 {
		t.Fatalf("expected direct Entrypoint=[env] Cmd=[], got Entrypoint=%v Cmd=%v", ep, cmd)
	}
	labels, _ := body["Labels"].(map[string]any)
	if _, hasService := labels[ServiceLabel]; hasService {
		t.Fatalf("one-shot container must not set %s label: %+v", ServiceLabel, labels)
	}
	if labels["nori.role"] != "one-shot" || labels["nori.one-shot-service"] != "api" {
		t.Fatalf("unexpected one-shot labels: %+v", labels)
	}
	hc, _ := body["HostConfig"].(map[string]any)
	if hc["NetworkMode"] != "none" || hc["ReadonlyRootfs"] != true || hc["Privileged"] != false || hc["AutoRemove"] == true {
		t.Fatalf("unexpected HostConfig: %+v", hc)
	}
	if int64(hc["Memory"].(float64)) != OneShotMemoryBytes || int64(hc["PidsLimit"].(float64)) != OneShotPidsLimit {
		t.Fatalf("unexpected resource limits: %+v", hc)
	}
	capDrop, _ := hc["CapDrop"].([]any)
	secOpt, _ := hc["SecurityOpt"].([]any)
	if len(capDrop) != 1 || capDrop[0] != "ALL" || len(secOpt) != 1 || secOpt[0] != "no-new-privileges" {
		t.Fatalf("unexpected CapDrop=%v SecurityOpt=%v", capDrop, secOpt)
	}
	for _, forbidden := range []string{"Mounts", "Binds", "Tmpfs"} {
		if raw, ok := hc[forbidden]; ok && raw != nil {
			t.Fatalf("unexpected %s in one-shot HostConfig: %+v", forbidden, raw)
		}
	}
}
