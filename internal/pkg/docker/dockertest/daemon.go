// Package dockertest is a small stand-in for the Docker daemon. It speaks the
// part of the Docker HTTP API that NexusOps uses, so tests run the real client
// code without Docker.
//
// A container whose entrypoint is a shell is really executed as a process on
// this machine, with its volume mapped to a temporary directory. A container
// that publishes a port becomes a web server on a free port. An image whose
// name contains "missing" cannot be pulled, one that contains "broken" starts
// but answers every request with status 500, one that contains "wordy" writes a
// line of 40,000 characters.
package dockertest

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/archive"
	"github.com/docker/docker/pkg/stdcopy"

	pkgdocker "github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
)

// Container is one container of the stand-in.
type Container struct {
	ID     string
	Name   string
	Config container.Config
	Host   container.HostConfig

	Running  bool
	exitCode int
	hostPort string
	server   *httptest.Server
	cmd      *exec.Cmd
	done     chan struct{}
	stdout   []byte
	stderr   []byte
	lines    []logLine // output of a web server
}

type logLine struct {
	at   time.Time
	text string
}

// Daemon is the stand-in.
type Daemon struct {
	t      testing.TB
	server *httptest.Server

	hook       atomic.Pointer[func(action, image string) error]
	mu         sync.Mutex
	next       int
	containers map[string]*Container
	volumes    map[string]string // name -> directory
	networks   map[string]bool
	images     map[string]bool // built locally
	Started    []string        // images in the order their containers started
	Builds     []string        // file names of every build context, joined by spaces
	Pulled     []string        // images somebody asked the registry for
	Networks   []string        // names of the networks that were created
}

// New starts a stand-in that is stopped at the end of the test.
func New(t testing.TB) *Daemon {
	d := &Daemon{
		t:          t,
		containers: map[string]*Container{},
		volumes:    map[string]string{},
		networks:   map[string]bool{},
		images:     map[string]bool{},
	}
	d.server = httptest.NewServer(http.HandlerFunc(d.handle))
	t.Cleanup(func() {
		d.mu.Lock()
		for _, c := range d.containers {
			d.stopLocked(c, 137)
		}
		d.mu.Unlock()
		d.server.CloseClientConnections()
		d.server.Close()
	})
	return d
}

// Client returns a Docker client that is connected to the stand-in.
func (d *Daemon) Client() *pkgdocker.DockerClient {
	cli, err := client.NewClientWithOpts(
		client.WithHost("tcp://"+strings.TrimPrefix(d.server.URL, "http://")),
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		d.t.Fatalf("docker client: %v", err)
	}
	return pkgdocker.NewFromAPI(cli)
}

// Containers returns the images of all running containers, sorted.
func (d *Daemon) Containers() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var images []string
	for _, c := range d.containers {
		if c.Running {
			images = append(images, c.Config.Image)
		}
	}
	sort.Strings(images)
	return images
}

// Names returns the names of all running containers, sorted.
func (d *Daemon) Names() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	names := []string{}
	for _, c := range d.containers {
		if c.Running {
			names = append(names, c.Name)
		}
	}
	sort.Strings(names)
	return names
}

// Before calls hook before every request about a container, with the action
// (create, start, stop, remove, stats, logs, json) and the image. The hook may
// wait, as a slow Docker does; an error makes the request fail.
func (d *Daemon) Before(hook func(action, image string) error) { d.hook.Store(&hook) }

func (d *Daemon) before(w http.ResponseWriter, action, image string) bool {
	hook := d.hook.Load()
	if hook == nil {
		return true
	}
	if err := (*hook)(action, image); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return false
	}
	return true
}

// AddImage makes an image exist on this host, as if it had been built here.
func (d *Daemon) AddImage(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.images[name] = true
}

// Leftovers returns how many containers, volumes and networks exist.
func (d *Daemon) Leftovers() (containers, volumes, networks int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.containers), len(d.volumes), len(d.networks)
}

// Env returns the environment of the running containers of an image.
func (d *Daemon) Env(image string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.containers {
		if c.Config.Image == image && c.Running {
			return c.Config.Env
		}
	}
	return nil
}

// Crash ends every running container of an image.
func (d *Daemon) Crash(image string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.containers {
		if c.Config.Image == image {
			d.stopLocked(c, 1)
		}
	}
}

// Restart starts the ended containers of an image again, as Docker does with
// those that have a restart policy.
func (d *Daemon) Restart(image string) {
	d.mu.Lock()
	var ended []*Container
	for _, c := range d.containers {
		if c.Config.Image == image && !c.Running {
			ended = append(ended, c)
		}
	}
	d.mu.Unlock()
	for _, c := range ended {
		if err := d.start(c); err != nil {
			d.t.Errorf("restart of %s: %v", c.Name, err)
		}
	}
}

func (d *Daemon) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/v1.") {
		path = path[strings.Index(path[1:], "/")+1:]
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	w.Header().Set("Api-Version", "1.44")
	w.Header().Set("Content-Type", "application/json")

	switch {
	case parts[0] == "_ping":
		fmt.Fprint(w, "OK")
	case parts[0] == "images":
		d.handleImages(w, r, path)
	case parts[0] == "build":
		d.handleBuild(w, r)
	case parts[0] == "volumes":
		d.handleVolumes(w, r, parts)
	case parts[0] == "networks":
		d.handleNetworks(w, r, parts)
	case parts[0] == "containers" && len(parts) == 2 && parts[1] == "create":
		d.create(w, r)
	case parts[0] == "containers" && len(parts) == 2 && parts[1] == "json":
		d.list(w)
	case parts[0] == "containers" && len(parts) >= 2:
		d.mu.Lock()
		c := d.containers[parts[1]]
		d.mu.Unlock()
		if c == nil {
			fail(w, http.StatusNotFound, "No such container: "+parts[1])
			return
		}
		action := ""
		if len(parts) > 2 {
			action = parts[2]
		}
		called := action
		if r.Method == http.MethodDelete {
			called = "remove"
		}
		if d.before(w, called, c.Config.Image) {
			d.handleContainer(w, r, c, action)
		}
	default:
		fail(w, http.StatusNotImplemented, "not part of the stand-in: "+r.Method+" "+path)
	}
}

func fail(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"message": message})
}

func (d *Daemon) handleImages(w http.ResponseWriter, r *http.Request, path string) {
	if strings.HasSuffix(path, "/create") {
		image := r.URL.Query().Get("fromImage")
		d.mu.Lock()
		d.Pulled = append(d.Pulled, image)
		d.mu.Unlock()
		if strings.Contains(image, "missing") || strings.HasPrefix(strings.TrimPrefix(image, "docker.io/"), "nexusops/") {
			fmt.Fprintln(w, `{"error":"pull access denied, repository does not exist"}`)
			return
		}
		fmt.Fprintln(w, `{"status":"Download complete"}`)
		return
	}
	name := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
	d.mu.Lock()
	known := d.images[name]
	d.mu.Unlock()
	if !known {
		fail(w, http.StatusNotFound, "No such image: "+name)
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"Id": "sha256:" + name})
}

func (d *Daemon) handleBuild(w http.ResponseWriter, r *http.Request) {
	var names []string
	dockerfile := filepath.Clean(r.URL.Query().Get("dockerfile"))
	found := false
	tr := tar.NewReader(r.Body)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		name := filepath.Clean(h.Name)
		found = found || name == dockerfile
		if !strings.HasPrefix(name, ".git") {
			names = append(names, name)
		}
	}
	if !found {
		fmt.Fprintf(w, "{\"error\":\"Cannot locate specified Dockerfile: %s\"}\n", dockerfile)
		return
	}
	d.mu.Lock()
	d.Builds = append(d.Builds, strings.Join(names, " "))
	for _, tag := range r.URL.Query()["t"] {
		d.images[tag] = true
	}
	d.mu.Unlock()
	fmt.Fprintln(w, `{"stream":"Step 1/1 : FROM scratch\n"}`)
	fmt.Fprintln(w, `{"stream":"Successfully built\n"}`)
}

func (d *Daemon) handleVolumes(w http.ResponseWriter, r *http.Request, parts []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.Method == http.MethodDelete {
		delete(d.volumes, parts[1])
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var req struct{ Name string }
	json.NewDecoder(r.Body).Decode(&req)
	d.volumes[req.Name] = d.t.TempDir()
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{"Name": req.Name})
}

func (d *Daemon) handleNetworks(w http.ResponseWriter, r *http.Request, parts []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch r.Method {
	case http.MethodPost:
		var req struct{ Name string }
		json.NewDecoder(r.Body).Decode(&req)
		d.networks[req.Name] = true
		d.Networks = append(d.Networks, req.Name)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": req.Name})
	case http.MethodDelete:
		delete(d.networks, parts[1])
		w.WriteHeader(http.StatusNoContent)
	default:
		if !d.networks[parts[1]] {
			fail(w, http.StatusNotFound, "network not found")
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"Name": parts[1], "Id": parts[1]})
	}
}

func (d *Daemon) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		container.Config
		HostConfig container.HostConfig
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if !d.before(w, "create", req.Image) {
		return
	}
	name := r.URL.Query().Get("name")
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.containers {
		if name != "" && c.Name == name {
			fail(w, http.StatusConflict, "name is already in use: "+name)
			return
		}
	}
	d.next++
	c := &Container{
		ID:   fmt.Sprintf("%064x", d.next),
		Name: name, Config: req.Config, Host: req.HostConfig,
		done: make(chan struct{}),
	}
	d.containers[c.ID] = c
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{"Id": c.ID})
}

func (d *Daemon) list(w http.ResponseWriter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := []map[string]any{}
	for _, c := range d.containers {
		list = append(list, map[string]any{
			"Id": c.ID, "Names": []string{"/" + c.Name}, "Image": c.Config.Image, "Labels": c.Config.Labels,
		})
	}
	json.NewEncoder(w).Encode(list)
}

// local maps a path inside the container to a path on this machine.
func (d *Daemon) local(c *Container, path string) string {
	for _, m := range c.Host.Mounts {
		if strings.HasPrefix(path, m.Target) {
			return d.volumes[m.Source] + strings.TrimPrefix(path, m.Target)
		}
	}
	root, ok := d.volumes["root-"+c.ID[60:]]
	if !ok {
		root = d.t.TempDir()
		d.volumes["root-"+c.ID[60:]] = root
	}
	return filepath.Join(root, path)
}

func (d *Daemon) start(c *Container) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c.Running {
		return nil
	}
	select {
	case <-c.done: // it has run before
		c.done = make(chan struct{})
	default:
	}
	c.Running = true
	d.Started = append(d.Started, c.Config.Image)

	if len(c.Config.Entrypoint) > 0 {
		script := c.Config.Cmd[len(c.Config.Cmd)-1]
		for _, m := range c.Host.Mounts {
			script = strings.ReplaceAll(script, m.Target, d.volumes[m.Source])
		}
		cmd := exec.Command("/bin/sh", "-e", "-c", script)
		cmd.Dir = d.local(c, c.Config.WorkingDir)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, c.Config.Env...)
		out, errOut := &sink{c: c, d: d}, &sink{c: c, d: d, stderr: true}
		cmd.Stdout, cmd.Stderr = out, errOut
		if err := cmd.Start(); err != nil {
			return err
		}
		c.cmd = cmd
		go func() {
			err := cmd.Wait()
			d.mu.Lock()
			defer d.mu.Unlock()
			if !c.Running {
				return
			}
			code := 0
			if err != nil {
				code = 1
				if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() > 0 {
					code = ee.ExitCode()
				}
			}
			d.stopLocked(c, code)
		}()
		return nil
	}

	broken := strings.Contains(c.Config.Image, "broken")
	image := c.Config.Image
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken {
			http.Error(w, "broken", http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "hello from %s", image)
	}))
	u, _ := url.Parse(c.server.URL)
	c.hostPort = u.Port()
	c.lines = append(c.lines, logLine{time.Now(), "INFO listening"}, logLine{time.Now(), "ERROR first request failed"})
	if strings.Contains(image, "wordy") {
		c.lines = append(c.lines, logLine{time.Now(), strings.Repeat("x", 40_000)})
	}
	return nil
}

type sink struct {
	d      *Daemon
	c      *Container
	stderr bool
}

func (s *sink) Write(p []byte) (int, error) {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	if s.stderr {
		s.c.stderr = append(s.c.stderr, p...)
	} else {
		s.c.stdout = append(s.c.stdout, p...)
	}
	return len(p), nil
}

func (d *Daemon) stopLocked(c *Container, code int) {
	if !c.Running {
		return
	}
	c.Running = false
	c.exitCode = code
	if c.cmd != nil {
		_ = c.cmd.Process.Kill()
	}
	if c.server != nil {
		c.server.CloseClientConnections()
		go c.server.Close()
	}
	close(c.done)
}

func (d *Daemon) handleContainer(w http.ResponseWriter, r *http.Request, c *Container, action string) {
	switch {
	case r.Method == http.MethodDelete:
		d.mu.Lock()
		d.stopLocked(c, 137)
		delete(d.containers, c.ID)
		delete(d.volumes, "root-"+c.ID[60:])
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case action == "start":
		if err := d.start(c); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case action == "stop", action == "kill":
		d.mu.Lock()
		d.stopLocked(c, 137)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case action == "wait":
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-c.done:
		case <-r.Context().Done():
			return
		}
		json.NewEncoder(w).Encode(map[string]int{"StatusCode": c.exitCode})
	case action == "logs":
		// Interactive output is not needed: send it once the process has ended.
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		d.mu.Lock()
		done := c.done
		d.mu.Unlock()
		if c.server == nil {
			select {
			case <-done:
			case <-r.Context().Done():
				return
			}
		}
		d.mu.Lock()
		out, errOut := c.stdout, c.stderr
		for _, line := range c.lines {
			if !line.at.Before(unixTime(r.URL.Query().Get("since"))) {
				// Docker keeps a long line in pieces, each with its time.
				for text := line.text + "\n"; text != ""; {
					piece := text[:min(len(text), 16*1024)]
					text = text[len(piece):]
					if r.URL.Query().Get("timestamps") == "1" {
						out = append(out, line.at.UTC().Format("2006-01-02T15:04:05.000000000Z ")...)
					}
					out = append(out, piece...)
				}
			}
		}
		d.mu.Unlock()
		stdcopy.NewStdWriter(w, stdcopy.Stdout).Write(out)
		stdcopy.NewStdWriter(w, stdcopy.Stderr).Write(errOut)
		w.(http.Flusher).Flush()
		if c.server != nil && r.URL.Query().Get("follow") == "1" {
			select {
			case <-done:
			case <-r.Context().Done():
			}
		}
	case action == "archive" && r.Method == http.MethodGet:
		d.copyOut(w, r, c)
	case action == "archive" && r.Method == http.MethodPut:
		d.mu.Lock()
		dir := d.local(c, r.URL.Query().Get("path"))
		d.mu.Unlock()
		if _, err := os.Stat(dir); err != nil {
			fail(w, http.StatusNotFound, "Could not find the file "+dir)
			return
		}
		if err := archive.Untar(r.Body, dir, &archive.TarOptions{NoLchown: true}); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
		}
	case action == "stats":
		fmt.Fprint(w, `{"cpu_stats":{"cpu_usage":{"total_usage":200},"system_cpu_usage":2000,"online_cpus":2},"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":1000},"memory_stats":{"usage":1048576}}`)
	case action == "json":
		d.mu.Lock()
		defer d.mu.Unlock()
		ports := map[string][]map[string]string{}
		if c.hostPort != "" && len(c.Host.PortBindings) > 0 {
			for p := range c.Host.PortBindings {
				ports[string(p)] = []map[string]string{{"HostIp": "127.0.0.1", "HostPort": c.hostPort}}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{
			"Id": c.ID, "Name": "/" + c.Name,
			"State":           map[string]any{"Running": c.Running, "ExitCode": c.exitCode},
			"NetworkSettings": map[string]any{"Ports": ports},
		})
	default:
		fail(w, http.StatusNotImplemented, "not part of the stand-in: "+action)
	}
}

// unixTime reads "<seconds>[.<nanoseconds>]", the form in which the client sends
// times.
func unixTime(v string) time.Time {
	seconds, nanos, _ := strings.Cut(v, ".")
	sec, _ := strconv.ParseInt(seconds, 10, 64)
	nsec, _ := strconv.ParseInt((nanos + "000000000")[:9], 10, 64)
	return time.Unix(sec, nsec)
}

func (d *Daemon) copyOut(w http.ResponseWriter, r *http.Request, c *Container) {
	d.mu.Lock()
	path := r.URL.Query().Get("path")
	local := d.local(c, path)
	d.mu.Unlock()
	info, err := os.Stat(local)
	if err != nil {
		fail(w, http.StatusNotFound, "Could not find the file "+path)
		return
	}
	w.Header().Set("X-Docker-Container-Path-Stat", "e30=")
	var stream io.ReadCloser
	if info.IsDir() && strings.HasSuffix(path, "/.") {
		stream, err = archive.TarWithOptions(local, &archive.TarOptions{})
	} else {
		stream, err = archive.TarWithOptions(filepath.Dir(local), &archive.TarOptions{IncludeFiles: []string{filepath.Base(local)}})
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer stream.Close()
	io.Copy(w, stream)
}

// Port returns the published port of the first running container of an image.
func (d *Daemon) Port(image string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.containers {
		if c.Config.Image == image && c.Running {
			port, _ := strconv.Atoi(c.hostPort)
			return port
		}
	}
	return 0
}
