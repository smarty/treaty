// Command treaty is Treaty: it reads a codebase into a contract graph and
// checks, slices and draws it. This is the composition root.
//
// One treaty server runs on this machine at a fixed port and serves the live
// map of every repository a session works in. Each agent session runs
// treaty mcp, a shim that relays its MCP stream to that server, starting
// the server when none runs and rejoining it when it restarts.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/smarty/treaty/internal/adapters/cli"
	"github.com/smarty/treaty/internal/adapters/filesystem"
	"github.com/smarty/treaty/internal/adapters/gitvcs"
	"github.com/smarty/treaty/internal/adapters/htmlmap"
	"github.com/smarty/treaty/internal/adapters/language/csharp"
	"github.com/smarty/treaty/internal/adapters/language/golang"
	"github.com/smarty/treaty/internal/adapters/language/javascript"
	"github.com/smarty/treaty/internal/adapters/language/python"
	"github.com/smarty/treaty/internal/adapters/mcp"
	"github.com/smarty/treaty/internal/adapters/pipeline"
	"github.com/smarty/treaty/internal/adapters/web"
	"github.com/smarty/treaty/internal/app"
)

// stamp is the release version, set when a release is built, by
// -ldflags "-X main.stamp=v0.2.0". See version.
var stamp string

const (
	// patience is how long a session waits for the treaty server to come
	// back before failing the requests it sent.
	patience = 15 * time.Second

	// startup is how long a session waits for a treaty server it started to
	// answer.
	startup = 10 * time.Second

	// settle is how long a newly started server waits for a page left open
	// by the server it replaced to reconnect, before opening a browser.
	settle = 3 * time.Second

	// maxLog is how large ~/.treaty/daemon.log grows before a new server
	// starts it over.
	maxLog = 1024 * 1024
)

// launcher reaches the one treaty server on this machine, for the
// repository at root.
type launcher struct {
	root string
}

// sessions answers each agent session's MCP requests from its project's
// live graph.
type sessions struct{}

func main() {
	workingDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "treaty: %v\n", err)
		os.Exit(2)
	}

	root, args, err := cli.Directory(os.Args[1:], workingDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "treaty: %v\n", err)
		os.Exit(2)
	}

	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	service, _ := build(root)
	service.UsePipeline(pipeline.Detect(os.Getenv, gitvcs.New(root).Prefix, os.Stdout))
	os.Exit(cli.Run(args, service, launcher{root: root}, os.Stdin, os.Stdout, os.Stderr))
}

// Daemon is the treaty server: it serves every open project until no
// session has been open for app.ProjectGrace, someone runs treaty restart,
// or the treaty executable is replaced, which lets a newly built treaty
// take over.
func (this launcher) Daemon(port int, stderr io.Writer) error {
	projects := app.NewProjects(open, app.ProjectGrace)
	server, err := web.Listen(projects, sessions{}, version(), port)
	if err != nil {
		return fmt.Errorf("the treaty server cannot listen on port %d: %w", port, err)
	}

	defer func() { _ = server.Close() }()
	fmt.Fprintf(stderr, "treaty: %s server %d serving at %s\n", time.Now().Format(time.DateTime), os.Getpid(), server.URL())
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	reason := "interrupted"
	select {
	case <-projects.Idle():
		reason = "no session is open"
	case <-server.Stopped():
		reason = "asked to stop"
	case <-replaced():
		reason = "treaty was rebuilt"
	case <-interrupted:
	}

	fmt.Fprintf(stderr, "treaty: %s server %d stopping: %s\n", time.Now().Format(time.DateTime), os.Getpid(), reason)
	return nil
}

// MCP relays an agent session to the treaty server, starting it when none
// runs, and keeps the session going across restarts of the server.
func (this launcher) MCP(port int, in io.Reader, out, stderr io.Writer) error {
	connect := this.connect(port, func(session *web.Session) {
		fmt.Fprintf(stderr, "treaty: live map at %s\n", session.Map)
	})

	return mcp.NewShim(connect, patience).Serve(in, out)
}

// Restart stops the treaty server; its sessions start a new one and rejoin.
func (this launcher) Restart(port int, stderr io.Writer) error {
	base := baseURL(port)
	if err := web.Stop(base); errors.Is(err, web.ErrNoServer) {
		fmt.Fprintln(stderr, "treaty: no treaty server is running")
		return nil
	} else if err != nil {
		return err
	}

	fmt.Fprintln(stderr, "treaty: stopped the treaty server; open sessions start a new one and rejoin")
	return nil
}

// Open opens a directory's project on the treaty server, starting the
// server when none runs, and keeps it open without an agent session until
// the person closes its tab. A browser opens on the map when no page shows
// the server's projects.
func (this launcher) Open(port int, dir string, stderr io.Writer) error {
	opened, err := this.open(port, dir, false)
	if err != nil {
		return err
	}

	fmt.Fprintf(stderr, "treaty: live map at %s; close its tab to close it\n", opened.URL)
	return nil
}

// Serve opens this directory's project as Open does, and closes it again
// when interrupted, unless it was open already.
func (this launcher) Serve(port int, open bool, stderr io.Writer) error {
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	opened, err := this.open(port, "", open)
	if err != nil {
		return err
	}

	fmt.Fprintf(stderr, "treaty: live map at %s (Ctrl-C to close it)\n", opened.URL)
	<-interrupted
	if opened.Opened {
		_ = web.Close(baseURL(port), opened.Slug)
	}

	return nil
}

// open opens a directory's project, the root when dir is empty, starting
// or replacing the server as connect does, and opens a browser on its map
// when no page shows the server's projects, or always when force is set.
func (this launcher) open(port int, dir string, force bool) (result web.OpenedProject, err error) {
	root := this.root
	if dir != "" {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(this.root, dir)
		}

		if root, err = filepath.Abs(dir); err != nil {
			return result, err
		}
	}

	if info, err := os.Stat(root); err != nil {
		return result, err
	} else if !info.IsDir() {
		return result, fmt.Errorf("%s is not a directory", root)
	}

	base := baseURL(port)
	started := false
	result, err = web.Open(base, root)
	if errors.Is(err, web.ErrProtocol) {
		_ = web.Stop(base)
		err = web.ErrNoServer
	}

	if errors.Is(err, web.ErrNoServer) {
		if err := this.startServer(port); err != nil {
			return result, err
		}

		started = true
		result, err = web.Open(base, root)
	}

	if err != nil {
		return result, err
	}

	if force {
		browse(result.URL)
	} else {
		browseUnlessShown(base, result.URL, started)
	}

	return result, nil
}

// startServer spawns the treaty server and waits until it answers.
func (this launcher) startServer(port int) error {
	if err := spawn(port); err != nil {
		return err
	}

	base, deadline := baseURL(port), time.Now().Add(startup)
	for {
		time.Sleep(100 * time.Millisecond)
		if _, err := web.Pages(base); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return err
		}
	}
}

// browseUnlessShown opens a browser on a map unless a page already shows
// the server's projects. A server that was just started waits a moment
// first, since a page left open by the server it replaced reconnects
// within seconds.
func browseUnlessShown(base, url string, started bool) {
	if started {
		time.Sleep(settle)
	}

	if shown, err := web.Pages(base); err == nil && !shown {
		browse(url)
	}
}

// URL finds this directory's live map.
func (this launcher) URL(port int) (url string, err error) {
	url, err = web.FindMap(baseURL(port), this.root)
	if errors.Is(err, web.ErrNoServer) {
		return "", nil
	}

	return url, err
}

// connect opens this directory's session to the treaty server, starting
// the server when none answers, or when one of another protocol does.
func (this launcher) connect(port int, attached func(*web.Session)) func() (io.ReadWriteCloser, error) {
	base := baseURL(port)
	return func() (io.ReadWriteCloser, error) {
		session, err := web.Attach(base, this.root)
		if errors.Is(err, web.ErrProtocol) {
			_ = web.Stop(base)
			session, err = this.await(base)
		}

		started := false
		if errors.Is(err, web.ErrNoServer) {
			if err := spawn(port); err != nil {
				return nil, err
			}

			started = true
			session, err = this.await(base)
		}

		if err != nil {
			return nil, err
		}

		// A session that started the server shows its map, unless a page
		// left open from before finds the new server.
		if started {
			go browseUnlessShown(base, session.Map, true)
		}

		attached(session)
		return session, nil
	}
}

// await attaches once a treaty server answers, within startup.
func (this launcher) await(base string) (session *web.Session, err error) {
	deadline := time.Now().Add(startup)
	for {
		time.Sleep(100 * time.Millisecond)
		session, err = web.Attach(base, this.root)
		if !errors.Is(err, web.ErrNoServer) && !errors.Is(err, web.ErrProtocol) || time.Now().After(deadline) {
			return session, err
		}
	}
}

func (sessions) Serve(project *app.Project, mapURL string, joined bool, in io.Reader, out io.Writer) error {
	return mcp.New(project.Live, version(), mapURL, joined).Serve(in, out)
}

func baseURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func browse(url string) {
	command := "xdg-open"
	switch runtime.GOOS {
	case "darwin":
		command = "open"
	case "windows":
		command = "explorer"
	}

	_ = exec.Command(command, url).Start()
}

// build wires the use cases of the repository at root, and its tests.
func build(root string) (*app.Service, *app.Tests) {
	extractors := app.Extractors{golang.NewExtractor(), javascript.NewExtractor(), python.NewExtractor(), csharp.NewExtractor()}
	service := app.NewService(
		root,
		filesystem.NewConfig(root),
		extractors,
		[]app.Dialect{golang.NewDialect(), javascript.NewDialect(javascript.LanguageJavaScript), javascript.NewDialect(javascript.LanguageTypeScript), python.NewDialect(), csharp.NewDialect()},
		gitvcs.New(root),
		filesystem.NewWorkspace(root),
		htmlmap.New(),
		filesystem.NewAgentConfig(root),
		filesystem.NewThemes(treatyHome("themes")),
		filesystem.NewPreferences(treatyHome("settings.json")),
	)

	suites := []app.TestSuite{golang.NewTestSuite(), csharp.NewTestSuite(), python.NewTestSuite(), javascript.NewTestSuite(javascript.LanguageJavaScript), javascript.NewTestSuite(javascript.LanguageTypeScript)}
	service.UseTestSuites(suites...)
	return service, app.NewTests(root, extractors, suites)
}

// open builds and starts the live graph of the repository at root, for the
// treaty server.
func open(root string) (*app.Live, func(), error) {
	if info, err := os.Stat(root); err != nil {
		return nil, nil, err
	} else if !info.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a directory", root)
	}

	service, tests := build(root)
	live := app.NewLive(service, filesystem.NewWatcher(root))
	live.UseTests(tests)
	stop := make(chan struct{})
	live.Start(stop)
	return live, func() { close(stop) }, nil
}

// replaced closes when the treaty executable is replaced, as go install
// does, so the server stops and its sessions start the new one.
func replaced() <-chan struct{} {
	result := make(chan struct{})
	path, err := os.Executable()
	if err != nil {
		return result
	}

	before, err := os.Stat(path)
	if err != nil {
		return result
	}

	go func() {
		for range time.Tick(2 * time.Second) {
			if now, err := os.Stat(path); err == nil && (!os.SameFile(before, now) || !now.ModTime().Equal(before.ModTime())) {
				close(result)
				return
			}
		}
	}()

	return result
}

// spawn starts the treaty server apart from this session, so it outlives
// it; it logs to ~/.treaty/daemon.log. Several sessions may start one at
// once: the first to take the port serves and the rest exit.
func spawn(port int) error {
	path, err := os.Executable()
	if err != nil {
		return err
	}

	logFile, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return err
	}

	if name := treatyHome("daemon.log"); name != "" {
		_ = os.MkdirAll(filepath.Dir(name), 0o755)
		flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
		if info, err := os.Stat(name); err == nil && info.Size() > maxLog {
			flags |= os.O_TRUNC
		}

		if file, err := os.OpenFile(name, flags, 0o644); err == nil {
			_ = logFile.Close()
			logFile = file
		}
	}

	defer func() { _ = logFile.Close() }()
	command := exec.Command(path, "daemon", "--port", strconv.Itoa(port))
	command.Dir = os.TempDir()
	command.Stdout, command.Stderr = logFile, logFile
	command.SysProcAttr = detached()
	if err := command.Start(); err != nil {
		return err
	}

	// Waiting reaps the server if it stops while this session runs.
	go func() { _ = command.Wait() }()
	return nil
}

// treatyHome names a path in ~/.treaty, where a person's themes and
// preferences live across repositories; empty when there is no home
// directory, which keeps the built-in themes and saves nothing.
func treatyHome(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, ".treaty", name)
}

// Version names this build of treaty.
func (this launcher) Version() string { return version() }

// version names this build: the stamp a release build sets, or else the
// version Go recorded, which is the module version for go install
// github.com/smarty/treaty/cmd/treaty@v0.2.0 and one made from the commit
// for a build from a clone, or else "dev".
func version() string {
	if stamp != "" {
		return stamp
	}

	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	return "dev"
}
