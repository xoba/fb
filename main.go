package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing/fstest"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/dhowden/tag"
	"github.com/microcosm-cc/bluemonday"
	"github.com/parquet-go/parquet-go"
	"github.com/rwcarlsen/goexif/exif"
	exiftiff "github.com/rwcarlsen/goexif/tiff"
	"github.com/xuri/excelize/v2"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	_ "modernc.org/sqlite"
)

const (
	// assetPrefix is a reserved URL namespace for resources embedded in the
	// binary (MathJax and its fonts). Filesystem paths under it are shadowed.
	assetPrefix = "_fb"

	// localCSSName, when present in a served markdown file's directory or any
	// ancestor up to the serve root, is linked into the rendered page. Outer
	// directories are linked first so the nearest file wins the cascade.
	localCSSName = ".fb.css"
)

//go:embed assets/mathjax assets/favicon.png
var embeddedAssets embed.FS

func main() {
	usage := func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [-port N] [-open] [-version] [SERVE_PATH]\n\nServes SERVE_PATH (default: your home directory) on localhost.\nThe port defaults to $FB_PORT, then the config file, then 3030;\nif taken, the next free port is used (the startup log names it).\n-open points the default browser at the served URL.\nAn optional config file at ~/.config/fb/config ($XDG_CONFIG_HOME\nrespected) holds \"port = N\" and \"root = PATH\" lines — the way to\nconfigure the brew service, which takes no flags.\n", filepath.Base(os.Args[0]))
	}
	flag.Usage = usage
	cfg := readConfig()
	port := flag.Int("port", defaultPort(cfg.port), "localhost port to listen on")
	openFlag := flag.Bool("open", false, "open the default browser at the served URL")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("fb %s\n", resolvedVersion())
		return
	}

	rootArg, err := parseRootArg(flag.Args(), cfg.root)
	if err != nil {
		usage()
		os.Exit(2)
	}
	if *port < 1 || *port > 65535 {
		log.Fatalf("port %d out of range", *port)
	}

	root, err := resolveRoot(rootArg)
	if err != nil {
		log.Fatal(err)
	}

	if _, err := exec.LookPath("pandoc"); err != nil {
		log.Fatal("pandoc is required but was not found in PATH")
	}

	// os.Root confines every filesystem operation to the serve root, so a
	// symlink inside the tree cannot point browsing (or anything built on
	// top of it) at files outside it — plain os.DirFS follows symlinks
	// anywhere.
	osRoot, err := os.OpenRoot(root)
	if err != nil {
		log.Fatal(err)
	}
	handler := fileServer{fsys: osRoot.FS(), pandoc: "pandoc", dir: root}

	bound, listeners, err := listenFree(*port)
	if err != nil {
		log.Fatal(err)
	}
	if bound != *port {
		log.Printf("port %d is taken; using the next free port", *port)
	}
	url := fmt.Sprintf("http://localhost:%d/", bound)
	log.Printf("serving %s at %s", root, url)
	if *openFlag {
		openInBrowser(url)
	}
	// Services restart themselves when their binary is upgraded (see
	// watchSelf); manual terminal runs never do. selfrestart = off in the
	// config file opts a service out.
	selfRestart := cfg.selfRestart != "off" && !stdoutIsTerminal()
	if err := serve(handler, listeners, selfRestart); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// openInBrowser points the default browser at url. Best-effort: -open is
// a convenience, so failure only logs. The listeners are already bound
// when this runs, so an eagerly connecting browser just waits in the
// accept backlog.
func openInBrowser(url string) {
	for _, tool := range []string{"open", "xdg-open"} {
		if p, err := exec.LookPath(tool); err == nil {
			if err := exec.Command(p, url).Start(); err != nil {
				log.Printf("open browser: %v", err)
			}
			return
		}
	}
	log.Printf("cannot open a browser here; visit %s yourself", url)
}

// defaultPort resolves the port used when the -port flag is absent:
// FB_PORT wins, then the config file, then 3030.
func defaultPort(configured int) int {
	if n, err := strconv.Atoi(os.Getenv("FB_PORT")); err == nil && n >= 1 && n <= 65535 {
		return n
	}
	if configured != 0 {
		return configured
	}
	return 3030
}

// fileConfig is what ~/.config/fb/config can set. Zero values mean unset.
type fileConfig struct {
	port        int
	root        string
	selfRestart string // "on", "off", or "" (default: on for services)
}

// configPath honors $XDG_CONFIG_HOME, falling back to ~/.config.
func configPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home := userHome()
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "fb", "config")
}

// readConfig parses the optional config file: "key = value" lines with #
// comments, keys port and root. It exists for contexts that cannot pass
// flags — a brew services plist above all — so command-line flags and
// FB_PORT always beat it. Bad lines are warned about and skipped rather
// than fatal: a keep-alive service that dies on a typo just crash-loops.
func readConfig() fileConfig {
	var cfg fileConfig
	path := configPath()
	if path == "" {
		return cfg
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg // absent config is the normal case
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			log.Printf("config %s: ignoring line %q (want key = value)", path, line)
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "port":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 65535 {
				log.Printf("config %s: ignoring invalid port %q", path, value)
				continue
			}
			cfg.port = n
		case "root":
			if value == "~" || strings.HasPrefix(value, "~/") {
				value = filepath.Join(userHome(), strings.TrimPrefix(value, "~"))
			}
			cfg.root = value
		case "selfrestart":
			switch strings.ToLower(value) {
			case "on", "off":
				cfg.selfRestart = strings.ToLower(value)
			default:
				log.Printf("config %s: ignoring invalid selfrestart %q (want on or off)", path, value)
			}
		default:
			log.Printf("config %s: ignoring unknown key %q", path, key)
		}
	}
	return cfg
}

// listenFree binds both loopback stacks (IPv4 and IPv6) on the first free
// port at or above want, scanning sequentially — 3031, 3032, … — so a
// taken port moves the server up instead of killing it. The chosen port
// is announced in the startup log so a user finding something else on
// 3030 can locate their server.
func listenFree(want int) (int, []net.Listener, error) {
	var firstErr error
	for port := want; port < want+100 && port <= 65535; port++ {
		listeners := make([]net.Listener, 0, 2)
		for _, spec := range []struct {
			network string
			addr    string
		}{
			{network: "tcp4", addr: fmt.Sprintf("127.0.0.1:%d", port)},
			{network: "tcp6", addr: fmt.Sprintf("[::1]:%d", port)},
		} {
			ln, err := net.Listen(spec.network, spec.addr)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				for _, open := range listeners {
					_ = open.Close()
				}
				listeners = nil
				break
			}
			listeners = append(listeners, ln)
		}
		if listeners != nil {
			return port, listeners, nil
		}
	}
	return 0, nil, fmt.Errorf("no free port within 100 of %d: %w", want, firstErr)
}

func serve(handler http.Handler, listeners []net.Listener, selfRestart bool) error {
	errc := make(chan error, len(listeners))
	servers := make([]*http.Server, 0, len(listeners))
	for _, ln := range listeners {
		srv := &http.Server{
			Handler:           hostGuard(handler),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       60 * time.Second,
			IdleTimeout:       120 * time.Second,
			// No WriteTimeout: slow renders (pandoc, sips) and large CSV
			// exports legitimately take a while before and during the
			// response.
		}
		servers = append(servers, srv)
		go func() {
			errc <- srv.Serve(ln)
		}()
	}

	if selfRestart {
		watchSelf(func() {
			// Drain in-flight requests, then let Serve return
			// ErrServerClosed: main exits cleanly and the service's
			// KeepAlive relaunches through its stable path — which now
			// names the new binary.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, srv := range servers {
				_ = srv.Shutdown(ctx)
			}
		})
	}

	return <-errc
}

// watchSelf arms watchBinary for the running executable — how a brew
// upgrade or service.sh redeploy hands the service a new build without
// restarting it. Without this the old process would keep serving until
// someone remembered brew services restart.
func watchSelf(shutdown func()) {
	exe, err := os.Executable()
	if err == nil {
		err = watchBinary(exe, time.Minute, 5*time.Second, shutdown)
	}
	if err != nil {
		log.Printf("self-restart watch unavailable: %v", err)
	}
}

// watchBinary invokes shutdown once the file at path is replaced — a
// different inode whose mtime has settled for at least settle, so a
// half-written copy is never acted on (brew and service.sh both replace
// atomically via rename anyway). A failed stat just means the swap is in
// progress; the next tick sees the new file.
func watchBinary(path string, interval, settle time.Duration, shutdown func()) error {
	start, err := os.Stat(path)
	if err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			now, err := os.Stat(path)
			if err != nil || os.SameFile(start, now) {
				continue
			}
			if time.Since(now.ModTime()) < settle {
				continue
			}
			log.Printf("binary %s was replaced; restarting to serve the new build", path)
			shutdown()
			return
		}
	}()
	return nil
}

// stdoutIsTerminal distinguishes a manual terminal run from a service
// writing to a log file; only services self-restart.
func stdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// hostGuard rejects requests whose Host header is not a loopback name. fb
// authenticates nothing, so without this check a DNS-rebinding attack — a
// website whose name re-resolves to 127.0.0.1 — would read every served file
// with the victim's browser. Browsers always send Host; the allowlist is
// what they legitimately use to reach fb.
func hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopbackHost reports whether a Host header value names loopback, with or
// without a port.
func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// heavyWorkSlots bounds how much individually-capped heavyweight work —
// pandoc renders, tar extractions, sqlite temp copies, HEIC conversions,
// parquet decodes, in-memory query staging — runs at once. The per-request
// caps mean little if a page can open unlimited parallel navigations; this
// keeps a burst from multiplying the caps into real memory/CPU exhaustion.
const heavyWorkSlots = 4

var heavySem = make(chan struct{}, heavyWorkSlots)

// acquireHeavy takes a heavyweight-work slot, waiting until one frees up or
// the context is canceled.
func acquireHeavy(ctx context.Context) (release func(), ok bool) {
	select {
	case heavySem <- struct{}{}:
		return func() { <-heavySem }, true
	case <-ctx.Done():
		return nil, false
	}
}

// tryAcquireHeavy takes a slot without waiting, for optional decoration
// (like README previews) that is better skipped than queued.
func tryAcquireHeavy() (release func(), ok bool) {
	select {
	case heavySem <- struct{}{}:
		return func() { <-heavySem }, true
	default:
		return nil, false
	}
}

// parseRootArg accepts an optional serve path; with none the server offers
// the config file's root, or failing that the user's home directory.
func parseRootArg(args []string, configured string) (string, error) {
	switch {
	case len(args) == 0:
		if configured != "" {
			return configured, nil
		}
		if home := userHome(); home != "" {
			return home, nil
		}
		return "", errors.New("cannot determine home directory; pass a serve path")
	case len(args) == 1 && args[0] != "-h" && args[0] != "--help":
		return args[0], nil
	}
	return "", errors.New("expected at most one serve path")
}

func resolveRoot(root string) (string, error) {
	if root == "" {
		return "", errors.New("serve path is required")
	}

	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}

	return abs, nil
}

type fileServer struct {
	fsys   fs.FS
	pandoc string

	// base is the URL path prefix at which fsys is mounted: "" for the serve
	// root, or the container's URL path (e.g. "/notes/bundle.zip" or
	// "/mail/message.eml") when fsys contains its virtual members.
	base string

	// Email mounts have their own nesting budget; opening an attachment must
	// not consume one of the archive-within-archive levels.
	emlDepth int

	// dir is the OS path of fsys's root when it is a real directory, and ""
	// when fsys is archive-backed. It lets sqlite databases be opened in
	// place — no copy, no size cap.
	dir string
}

func (s fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Baseline hardening on every response: no MIME sniffing (a file's
	// bytes stay their declared type), no embedding as a cross-origin
	// subresource, no framing of fb pages (which keeps planted content —
	// see handleDrop — from being driven from another site in iframes),
	// no <base>-tag or plugin tricks, forms aimed only at fb itself, and
	// no served paths leaking into Referers of outbound links.
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Security-Policy",
		"base-uri 'none'; object-src 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "no-referrer")

	name := requestName(r.URL.Path)

	if name == assetPrefix || strings.HasPrefix(name, assetPrefix+"/") {
		s.serveInternal(w, r, name)
		return
	}

	preventCaching(w.Header(), r.Header)

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.route(w, r, name, 0)
}

// route dispatches a request for name within s.fsys, descending into zip
// archives as if they were directories.
func (s fileServer) route(w http.ResponseWriter, r *http.Request, name string, depth int) {
	info, err := fs.Stat(s.fsys, name)
	if err != nil {
		s.routeIntoArchive(w, r, name, depth)
		return
	}

	if info.IsDir() {
		if r.URL.Query().Get("view") == "inbox" {
			s.serveEMLInbox(w, r, name)
			return
		}
		s.serveDirectory(w, r, name)
		return
	}

	ext := strings.ToLower(path.Ext(viewName(name)))
	raw := r.URL.Query().Get("raw") == "1"
	browserView := !raw && wantsDocument(r.Header)
	if browserView && s.serveLineView(w, r, name, info) {
		return
	}
	if ext == ".eml" && !raw && (browserView || r.URL.Query().Has("eml-part")) {
		s.serveEML(w, r, name, info)
		return
	}

	// Markdown renders for every client (the server's original purpose);
	// other pandoc-supported documents render only on browser navigation so
	// curl and scripts still get the original bytes. An explicit raw request
	// also bypasses Markdown conversion (including Save a Copy in the Mac app).
	if format, ok := pandocFormats[ext]; ok && !raw && (ext == ".md" || browserView) {
		s.serveDocument(w, r, name, info, format)
		return
	}

	// Async stat fetches come from scripts, not navigations, so handle them
	// ahead of the browser-view gating.
	if r.URL.Query().Get("stat") != "" && isTabularContainer(name) && ext != ".xlsx" {
		s.serveSQLiteStat(w, r, name, info)
		return
	}

	// Converted image previews are subresources, also ahead of the gating.
	if r.URL.Query().Get("jpeg") == "1" && needsJPEGPreview(name) {
		s.serveHEICPreview(w, r, name, info)
		return
	}

	if browserView {
		switch {
		case tableDelims[ext] != 0:
			s.serveTable(w, r, name, info)
			return
		case ext == ".parquet":
			s.serveParquet(w, r, name, info)
			return
		case isTabularContainer(name):
			// Gate on viewability before serveContainerListing's trailing
			// slash redirect: an oversized container must fall back to raw
			// at its own URL, so the browser downloads it under its real
			// filename rather than "download".
			if s.containerViewable(name, info) {
				s.serveContainerListing(w, r, name, info)
				return
			}
		case imageExts[ext]:
			s.serveImage(w, r, name, info)
			return
		case videoExts[ext]:
			s.serveVideo(w, r, name, info)
			return
		case audioExts[ext]:
			s.serveAudio(w, r, name, info)
			return
		case ext == ".plist":
			s.servePlist(w, r, name, info)
			return
		case ext == ".json":
			s.serveJSON(w, r, name, info)
			return
		case ext == ".typ":
			s.serveTypst(w, r, name, info)
			return
		case isGoModFile(name):
			s.serveGoMod(w, r, name, info)
			return
		case isICalendar(name):
			s.serveICalendar(w, r, name, info)
			return
		case highlightable(name):
			s.serveSource(w, r, name, info)
			return
		case isArchiveName(name):
			s.descendArchive(w, r, name, info, ".", depth)
			return
		}
	}

	s.serveRaw(w, r, name, info)
}

// routeIntoArchive handles paths that do not exist directly in s.fsys by
// checking whether some prefix is an archive or email to descend into, or a
// tabular container (spreadsheet, database) whose sheet or table is named.
func (s fileServer) routeIntoArchive(w http.ResponseWriter, r *http.Request, name string, depth int) {
	elems := strings.Split(name, "/")
	for i := range elems[:len(elems)-1] {
		prefix := path.Join(elems[:i+1]...)
		info, err := fs.Stat(s.fsys, prefix)
		if err != nil {
			break
		}
		if info.IsDir() {
			continue
		}
		if strings.EqualFold(path.Ext(viewName(prefix)), ".eml") {
			s.descendEML(w, r, prefix, info, path.Join(elems[i+1:]...), depth)
			return
		}
		if isArchiveName(prefix) {
			s.descendArchive(w, r, prefix, info, path.Join(elems[i+1:]...), depth)
			return
		}
		if isTabularContainer(prefix) && i == len(elems)-2 {
			s.serveContainerMember(w, r, prefix, info, elems[len(elems)-1])
			return
		}
		break
	}
	http.NotFound(w, r)
}

// viewName strips a trailing editor-backup marker, so files like README.md~
// get the same viewer as their base file. Used for type detection only; the
// actual file is read under its real name.
func viewName(name string) string {
	return strings.TrimSuffix(name, "~")
}

// isXLSX reports whether name should be treated as a workbook (as opposed
// to a sqlite database, the other tabular container kind).
func isXLSX(name string) bool {
	return strings.EqualFold(path.Ext(viewName(name)), ".xlsx")
}

func isTabularContainer(name string) bool {
	switch strings.ToLower(path.Ext(viewName(name))) {
	case ".xlsx", ".sqlite", ".sqlite3", ".db":
		return true
	}
	return false
}

// containerViewable reports whether a tabular container is within its
// viewer's size limits. On-disk sqlite databases have none (they are opened
// in place); archive-backed ones are bounded by the temp-copy cap.
func (s fileServer) containerViewable(name string, info fs.FileInfo) bool {
	if isXLSX(name) {
		return info.Size() <= maxXLSXBytes
	}
	return s.dir != "" || info.Size() <= maxSQLiteBytes
}

const (
	// maxArchiveBytes caps how much of a non-seekable file (an archive member,
	// including a nested archive) is buffered in memory for serving.
	maxArchiveBytes = 128 << 20

	// maxArchiveDepth bounds zip-within-zip nesting.
	maxArchiveDepth = 3
)

func isArchiveName(name string) bool {
	switch strings.ToLower(path.Ext(viewName(name))) {
	case ".zip", ".jar": // jars are zips
		return true
	}
	return isTarName(name)
}

func isTarName(name string) bool {
	l := strings.ToLower(viewName(name))
	return strings.HasSuffix(l, ".tar") || strings.HasSuffix(l, ".tar.gz") ||
		strings.HasSuffix(l, ".tgz") || strings.HasSuffix(l, ".tar.bz2")
}

// descendArchive serves inner (an fs path within the named archive) by
// mounting the archive as an fs.FS and routing through the ordinary pipeline,
// so members get listings, highlighting, and markdown rendering like any
// other file. An unreadable or oversized archive falls back to verbatim
// serving.
func (s fileServer) descendArchive(w http.ResponseWriter, r *http.Request, arcName string, info fs.FileInfo, inner string, depth int) {
	if depth >= maxArchiveDepth {
		http.NotFound(w, r)
		return
	}

	f, err := s.fsys.Open(arcName)
	if err != nil {
		http.Error(w, "cannot read archive", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	var arc fs.FS
	if isTarName(arcName) {
		// Tars extract fully into memory; zips stay lazy and cheap, so
		// only extraction takes a heavyweight slot. It is released before
		// routing so nested archives don't pile up slots.
		release, ok := acquireHeavy(r.Context())
		if !ok {
			http.Error(w, "server busy", http.StatusServiceUnavailable)
			return
		}
		arc, err = tarFS(viewName(arcName), f, info)
		release()
	} else {
		arc, err = zipFS(f, info)
	}
	if err != nil {
		log.Printf("open archive %s: %v", arcName, err)
		s.serveRaw(w, r, arcName, info)
		return
	}

	sub := fileServer{fsys: arc, pandoc: s.pandoc, base: s.base + "/" + arcName, emlDepth: s.emlDepth}
	sub.route(w, r, inner, depth+1)
}

// zipFS mounts a zip file lazily via its central directory; the caller must
// keep f open while the returned fs.FS is in use.
func zipFS(f fs.File, info fs.FileInfo) (fs.FS, error) {
	ra, ok := f.(io.ReaderAt)
	size := info.Size()
	if !ok {
		if size > maxArchiveBytes {
			return nil, fmt.Errorf("nested archive too large (%d bytes)", size)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return nil, err
		}
		ra, size = bytes.NewReader(data), int64(len(data))
	}
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return nil, err
	}
	sanitizeZipNames(zr)
	return zr, nil
}

// sanitizeZipNames makes member names usable as fs paths. Legacy zips store
// names in Latin-1 (or CP437) rather than UTF-8, and Go's zip fs.FS refuses
// to list any directory containing such a name — one bad entry breaks the
// whole listing. Decode non-UTF-8 names as Latin-1 (lossless byte-to-rune)
// and drop the entries whose names are still unusable. Must run before the
// first fs operation on zr, which is when its file tree gets built.
func sanitizeZipNames(zr *zip.Reader) {
	kept := zr.File[:0]
	dropped := 0
	for _, f := range zr.File {
		if !utf8.ValidString(f.Name) {
			f.Name = latin1ToUTF8(f.Name)
		}
		trimmed := strings.TrimSuffix(f.Name, "/") // directory entries carry a trailing slash
		if trimmed == "" || !fs.ValidPath(trimmed) || strings.Contains(trimmed, `\`) {
			dropped++
			continue
		}
		kept = append(kept, f)
	}
	zr.File = kept
	if dropped > 0 {
		log.Printf("zip: dropped %d entries with unusable names", dropped)
	}
}

func latin1ToUTF8(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

const (
	// maxTarFileBytes gates tar browsing on the raw file size as stored
	// (compressed or not); larger archives are served verbatim. Tars have no
	// index, so unlike zips they are read in full up front.
	maxTarFileBytes = 100 << 20

	// maxTarExtractedBytes is a safety ceiling on the decompressed content
	// held in memory, so a pathological compression bomb cannot exhaust it.
	maxTarExtractedBytes = 1 << 30
)

// tarFS reads an entire (possibly gzip- or bzip2-compressed) tar archive
// into an in-memory filesystem.
func tarFS(name string, f fs.File, info fs.FileInfo) (fs.FS, error) {
	if info.Size() > maxTarFileBytes {
		return nil, fmt.Errorf("tar too large (%d bytes)", info.Size())
	}

	var r io.Reader = f
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".tgz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	case strings.HasSuffix(lower, ".bz2"):
		r = bzip2.NewReader(f)
	}

	mfs := fstest.MapFS{}
	tr := tar.NewReader(r)
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		member := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
		if member == "." || !fs.ValidPath(member) {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			mfs[member] = &fstest.MapFile{Mode: fs.ModeDir | 0o755, ModTime: hdr.ModTime}
		case tar.TypeReg:
			data, err := io.ReadAll(io.LimitReader(tr, maxTarExtractedBytes-total+1))
			if err != nil {
				return nil, err
			}
			total += int64(len(data))
			if total > maxTarExtractedBytes {
				return nil, fmt.Errorf("tar contents exceed %d bytes", int64(maxTarExtractedBytes))
			}
			mfs[member] = &fstest.MapFile{Data: data, Mode: 0o644, ModTime: hdr.ModTime}
		}
	}
	return mfs, nil
}

// serveRaw serves a file verbatim. Unlike http.ServeFileFS it neither
// redirects index.html requests back to their directory nor requires a
// seekable file (zip members are not); non-seekable content is buffered.
func (s fileServer) serveRaw(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	f, err := s.fsys.Open(name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	// Keep inline display for viewable types, but make sure anything the
	// browser decides to download gets the file's real name — even when the
	// request URL ends in a slash.
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("inline", map[string]string{"filename": path.Base(name)}))

	// Active document types still display inline, but sandboxed: an HTML or
	// SVG file under the serve root (a cloned repo's docs, a downloaded
	// report) renders, while its scripts never run on fb's origin — where
	// they could read every served file.
	extType := mime.TypeByExtension(strings.ToLower(path.Ext(viewName(name))))
	if extType != "" && w.Header().Get("Content-Type") == "" {
		// Match the logical type used by the security policy below. In
		// particular, ServeContent must not re-sniff a backup such as .txt~
		// as HTML merely because its literal filename has an unknown suffix.
		// Preserve explicit types set by viewers that fall back to plain text.
		w.Header().Set("Content-Type", extType)
	}
	if activeContentType(extType) {
		w.Header().Set("Content-Security-Policy", "sandbox; frame-ancestors 'none'")
	}

	if rs, ok := f.(io.ReadSeeker); ok {
		if head, err := readHead(rs); err == nil {
			guardSniffedHTML(w, extType, head)
		}
		http.ServeContent(w, r, path.Base(name), info.ModTime(), rs)
		return
	}

	data, err := io.ReadAll(io.LimitReader(f, maxArchiveBytes+1))
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}
	if int64(len(data)) > maxArchiveBytes {
		http.Error(w, "archive member too large", http.StatusRequestEntityTooLarge)
		return
	}
	guardSniffedHTML(w, extType, data)
	http.ServeContent(w, r, path.Base(name), info.ModTime(), bytes.NewReader(data))
}

// activeContentType reports whether a MIME type lets the browser execute
// script in the serving origin when the content is navigated to.
func activeContentType(ctype string) bool {
	base, _, _ := strings.Cut(ctype, ";")
	switch strings.TrimSpace(base) {
	case "text/html", "image/svg+xml", "application/xhtml+xml":
		return true
	}
	return false
}

// readHead returns the first few hundred bytes of rs, restoring the read
// position, for content sniffing ahead of http.ServeContent.
func readHead(rs io.ReadSeeker) ([]byte, error) {
	head := make([]byte, 512)
	n, err := rs.Read(head)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return head[:n], nil
}

// guardSniffedHTML keeps a file whose extension yields no MIME type from
// being typed text/html by http.ServeContent's first-512-bytes sniffing: an
// extensionless payload of markup would otherwise execute on fb's origin.
// It displays as plain text instead.
func guardSniffedHTML(w http.ResponseWriter, extType string, head []byte) {
	if extType == "" && strings.HasPrefix(http.DetectContentType(head), "text/html") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
}

// wantsDocument reports whether a request is a browser navigation, as opposed
// to a subresource fetch (<link rel="stylesheet">, <script>, ...) or a
// non-browser client like curl. Only navigations get highlighted HTML; other
// fetches need the file verbatim.
func wantsDocument(h http.Header) bool {
	if dest := h.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "document"
	}
	return strings.Contains(h.Get("Accept"), "text/html")
}

// serveAsset serves resources compiled into the binary. They change only when
// the binary does, so unlike everything else they are allowed to be cached.
func serveAsset(w http.ResponseWriter, r *http.Request, name string) {
	w.Header().Set("Cache-Control", "max-age=86400")
	http.ServeFileFS(w, r, embeddedAssets, path.Join("assets", strings.TrimPrefix(name, assetPrefix+"/")))
}

// version is the release tag stamped at build time via
// -ldflags "-X main.version=…": service.sh stamps git describe, the brew
// formula its own version. Unset under go run and plain go build.
var version string

// startTime anchors the version probe's uptime line — which is also how
// a self-restart shows itself: fresh uptime, new version.
var startTime = time.Now()

// resolvedVersion is the release version: the ldflags stamp when present,
// else the module version that go install records, else "unknown".
func resolvedVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "unknown"
}

// serveVersion reports which build is running: the release version, the git
// revision stamped into the binary by go build (absent under go run and go
// test), the commit time, and whether the working tree was dirty.
// service.sh compares the revision against git HEAD to confirm a redeploy
// took effect.
func serveVersion(w http.ResponseWriter) {
	revision, vcsTime, modified := "unknown", "unknown", "unknown"
	goVersion := runtime.Version()
	if bi, ok := debug.ReadBuildInfo(); ok {
		goVersion = bi.GoVersion
		for _, kv := range bi.Settings {
			switch kv.Key {
			case "vcs.revision":
				revision = kv.Value
			case "vcs.time":
				vcsTime = kv.Value
			case "vcs.modified":
				modified = kv.Value
			}
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "version: %s\nrevision: %s\nvcs.time: %s\nmodified: %s\ngo: %s\nuptime: %s (since %s)\n",
		resolvedVersion(), revision, vcsTime, modified, goVersion,
		time.Since(startTime).Round(time.Second), startTime.Format(time.RFC3339))
}

// serveInternal handles the reserved /_fb/ namespace: embedded assets,
// the drag-and-drop upload and directory-cd endpoints, browsing of dropped
// files, and the health and version probes.
func (s fileServer) serveInternal(w http.ResponseWriter, r *http.Request, name string) {
	if name == assetPrefix+"/healthz" {
		preventCaching(w.Header(), r.Header)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
		return
	}

	if name == assetPrefix+"/version" {
		preventCaching(w.Header(), r.Header)
		serveVersion(w)
		return
	}

	if name == assetPrefix+"/drop" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		s.handleDrop(w, r)
		return
	}

	if name == assetPrefix+"/cd" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		s.handleCd(w, r)
		return
	}

	if name == assetPrefix+"/drops" || strings.HasPrefix(name, assetPrefix+"/drops/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		dir, err := dropsDir()
		if err != nil {
			http.Error(w, "drops unavailable", http.StatusInternalServerError)
			return
		}
		preventCaching(w.Header(), r.Header)
		// os.DirFS is fine here: the drops directory holds only regular
		// files fb itself created, so there are no symlinks to follow out.
		sub := fileServer{fsys: os.DirFS(dir), pandoc: s.pandoc, base: "/" + assetPrefix + "/drops", dir: dir}
		inner := strings.TrimPrefix(strings.TrimPrefix(name, assetPrefix+"/drops"), "/")
		if inner == "" {
			inner = "."
		}
		sub.route(w, r, inner, 0)
		return
	}

	serveAsset(w, r, name)
}

// sameOrigin reports whether a POST to a state-changing endpoint comes from
// fb's own pages or a non-browser client, rejecting cross-site forgeries:
// fb runs unauthenticated on loopback, so without this a web page the victim
// visits could fire CORS-simple POSTs at /_fb/drop (planting files that are
// then served back from fb's origin) or /_fb/cd (triggering disk searches).
// Browsers always mark cross-site posts in Sec-Fetch-Site; curl and scripts
// send neither marker nor Origin and are the same-machine clients the
// endpoints exist for.
func sameOrigin(r *http.Request) bool {
	switch sfs := r.Header.Get("Sec-Fetch-Site"); sfs {
	case "", "same-origin", "same-site", "none":
	default:
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || !isLoopbackHost(u.Host) {
			return false
		}
	}
	return true
}

var (
	dropsOnce sync.Once
	dropsPath string
	dropsErr  error
	dropSeq   atomic.Int64
)

// dropsDir is the per-process directory holding drag-and-dropped files.
func dropsDir() (string, error) {
	dropsOnce.Do(func() {
		dropsPath, dropsErr = os.MkdirTemp("", "fb-drops-")
	})
	return dropsPath, dropsErr
}

// maxDropBytes caps a single drag-and-dropped upload; nothing beyond the
// largest viewer cap (sqlite/tar at 100 MB) could be usefully viewed anyway.
const maxDropBytes = 100 << 20

// maxDropsBytes bounds the total retained drops; past it the oldest drop
// directories are evicted (see evictDrops).
const maxDropsBytes = 1 << 30

// handleDrop stores an uploaded file under a fresh sequence directory (so
// original basenames are kept without collisions) and replies with the URL
// where the copy is served through the ordinary pipeline.
func (s fileServer) handleDrop(w http.ResponseWriter, r *http.Request) {
	dir, err := dropsDir()
	if err != nil {
		http.Error(w, "drops unavailable", http.StatusInternalServerError)
		return
	}

	base := path.Base(r.URL.Query().Get("name"))
	if base == "." || base == "/" || base == ".." {
		base = "dropped"
	}

	// The directory name keeps its sequence-number prefix (drops stay
	// chronologically ordered in listings) plus a random suffix, so a page
	// that managed to post a drop still cannot address it blindly —
	// /_fb/drops/ URLs must not be guessable.
	seq := fmt.Sprintf("%06d-%s", dropSeq.Add(1), dropSuffix())
	seqDir := filepath.Join(dir, seq)
	if err := os.MkdirAll(seqDir, 0o755); err != nil {
		http.Error(w, "cannot store drop", http.StatusInternalServerError)
		return
	}

	f, err := os.Create(filepath.Join(seqDir, base))
	if err != nil {
		os.Remove(seqDir)
		http.Error(w, "cannot store drop", http.StatusInternalServerError)
		return
	}
	_, err = io.Copy(f, http.MaxBytesReader(w, r.Body, maxDropBytes))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// A truncated upload is not kept.
		os.Remove(f.Name())
		os.Remove(seqDir)
		http.Error(w, "upload failed: "+err.Error(), http.StatusBadRequest)
		return
	}

	evictDrops(dir, maxDropsBytes)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, (&url.URL{Path: "/" + assetPrefix + "/drops/" + seq + "/" + base}).String())
}

// evictDrops removes the oldest drop directories while their total size
// exceeds limit. The sequence-numbered names sort chronologically, so
// os.ReadDir's name order is oldest first.
func evictDrops(dir string, limit int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	sizes := make([]int64, len(entries))
	var total int64
	for i, e := range entries {
		sizes[i] = dirSize(filepath.Join(dir, e.Name()))
		total += sizes[i]
	}
	for i, e := range entries {
		if total <= limit {
			return
		}
		os.RemoveAll(filepath.Join(dir, e.Name()))
		total -= sizes[i]
	}
}

func dirSize(dir string) int64 {
	var total int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// dropSuffix returns 16 hex characters of randomness for a drop directory
// name, making drop URLs unguessable (see handleDrop).
func dropSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Entropy failure must not lose the upload; the sequence number
		// still keeps names unique.
		return "x"
	}
	return hex.EncodeToString(b[:])
}

// maxCdChildren caps how many immediate child names the browser reports for
// a dropped directory; a report that hits the cap is treated as truncated
// rather than complete when candidates are verified.
const maxCdChildren = 1000

// cdRequest is whatever the browser could learn about a dragged-in
// directory. Safari includes the folder's file:// URI outright; Chrome and
// Firefox expose only its name, its immediate child names, and sometimes a
// modification time.
type cdRequest struct {
	Name     string   `json:"name"`
	URIs     []string `json:"uris"`
	Children []string `json:"children"`
	Modified int64    `json:"modified"` // mtime in milliseconds, 0 when unknown
}

// handleCd resolves a directory dragged onto a page to its listing URL.
// Nothing is uploaded — the directory already lives on the machine this
// server browses, so the drop is just a change of directory.
func (s fileServer) handleCd(w http.ResponseWriter, r *http.Request) {
	if s.dir == "" {
		http.Error(w, "cd unavailable", http.StatusInternalServerError)
		return
	}

	var req cdRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	target, err := s.resolveCd(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	rel, ok := relToRoot(s.dir, target)
	if !ok {
		// The same answer as a failed search: whether an absolute path
		// exists, and where the serve root is, are not disclosed.
		http.Error(w, cdNotFoundMessage(req.Name), http.StatusNotFound)
		return
	}
	p := "/"
	if rel != "." {
		p = "/" + filepath.ToSlash(rel) + "/"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, (&url.URL{Path: p}).String())
}

// relToRoot maps an absolute directory to its serve path relative to root.
// When the raw comparison places it outside, both sides are retried with
// symlinks resolved: Spotlight reports canonical paths (/private/var/…)
// that must still land inside a root spelled through a symlink (/var/…).
func relToRoot(root, target string) (string, bool) {
	if rel := insideRel(root, target); rel != "" {
		return rel, true
	}
	r, err1 := filepath.EvalSymlinks(root)
	t, err2 := filepath.EvalSymlinks(target)
	if err1 == nil && err2 == nil {
		if rel := insideRel(r, t); rel != "" {
			return rel, true
		}
	}
	return "", false
}

// insideRel returns target relative to root when target sits at or below
// root, and "" otherwise.
func insideRel(root, target string) string {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	return rel
}

// cdNotFoundMessage is the uniform answer for a folder drop that cannot be
// resolved, whether the folder doesn't exist or exists outside the serve
// root.
func cdNotFoundMessage(name string) string {
	if name == "" {
		return "cannot find that folder"
	}
	return fmt.Sprintf("cannot find a folder named %q", name)
}

// resolveCd turns what the browser knew about a dropped directory into an
// absolute path on disk. A file:// URI names it outright; without one the
// name is searched for in order of where drags actually come from: the
// Desktop first (walked directly — it is small and most drags start
// there), then the home directory (walked breadth-first, so shallow
// folders surface within its budget), then Spotlight over the whole serve
// root, and finally a breadth-first walk that seeds the home directory
// alongside the root so depth N of both is probed together. Each early
// stage settles the drop only on an unambiguous verified match; anything
// else falls through to the wider search. Candidates must contain every
// child name the browser saw. macOS file-reference URIs (/.file/id=…)
// are skipped rather than resolved, since their paths would leak into
// served URLs; such drops fall through to the search.
func (s fileServer) resolveCd(ctx context.Context, req cdRequest) (string, error) {
	for _, raw := range req.URIs {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Scheme != "file" || u.Path == "" || strings.HasPrefix(u.Path, "/.file/") {
			continue
		}
		if p := filepath.Clean(u.Path); isDir(p) {
			return p, nil
		}
	}

	if req.Name == "" || req.Name != filepath.Base(req.Name) {
		return "", errors.New("drop carried no usable folder name")
	}

	home := userHome()
	desktop := filepath.Join(home, "Desktop")
	inRoot := func(p string) bool {
		if p == "" || home == "" || !isDir(p) {
			return false
		}
		rel, ok := relToRoot(s.dir, p)
		return ok && rel != "."
	}

	for _, stage := range []struct {
		seed   string
		budget time.Duration
	}{
		{desktop, 1500 * time.Millisecond},
		{home, 2500 * time.Millisecond},
	} {
		if !inRoot(stage.seed) {
			continue
		}
		if m := matchingDirs(walkDirs(ctx, []string{stage.seed}, req.Name, stage.budget), req, nil); len(m) == 1 {
			return m[0], nil
		}
	}

	var prior []string
	for _, p := range []string{desktop, home} {
		if inRoot(p) {
			prior = append(prior, p)
		}
	}

	candidates := spotlightDirs(ctx, s.dir, req.Name)
	if len(candidates) == 0 {
		seeds := []string{s.dir}
		if inRoot(home) {
			seeds = []string{home, s.dir}
		}
		candidates = walkDirs(ctx, seeds, req.Name, 3*time.Second)
	}

	matches := matchingDirs(candidates, req, prior)
	switch len(matches) {
	case 0:
		return "", errors.New(cdNotFoundMessage(req.Name))
	case 1:
		return matches[0], nil
	default:
		// Name the containing directories by basename only: full paths
		// would leak the filesystem layout into an error page.
		return "", fmt.Errorf("%d folders named %q match equally (e.g. in %s and %s)",
			len(matches), req.Name,
			filepath.Base(filepath.Dir(matches[0])), filepath.Base(filepath.Dir(matches[1])))
	}
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// userHome finds the user's home directory even without $HOME in the
// environment — launchd agents don't get one — by falling back to the
// passwd database.
func userHome() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

// matchingDirs filters candidate paths against the browser's view of the
// dropped directory: every child name seen in the browser must exist on
// disk, and when the browser's listing was complete (below the cap) the
// entry counts must agree exactly. Survivor ties are broken first by
// modification time — evidence from this very drag, but only when it
// singles one candidate out, since browsers fall back to "now" for a
// folder whose mtime they cannot read — and then by the location prior:
// a match inside an earlier prior directory beats one elsewhere.
func matchingDirs(candidates []string, req cdRequest, prior []string) []string {
	var matches []string
	seen := map[string]bool{}
	for _, c := range candidates {
		if seen[c] {
			continue
		}
		seen[c] = true
		entries, err := os.ReadDir(c)
		if err != nil {
			continue
		}
		if len(req.Children) < maxCdChildren && len(entries) != len(req.Children) {
			continue
		}
		onDisk := make(map[string]bool, len(entries))
		for _, e := range entries {
			onDisk[e.Name()] = true
		}
		ok := true
		for _, name := range req.Children {
			if !onDisk[name] {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, c)
		}
	}

	if len(matches) > 1 && req.Modified > 0 {
		var near []string
		when := time.UnixMilli(req.Modified)
		for _, m := range matches {
			if info, err := os.Stat(m); err == nil {
				if d := info.ModTime().Sub(when); d > -2*time.Second && d < 2*time.Second {
					near = append(near, m)
				}
			}
		}
		if len(near) == 1 {
			matches = near
		}
	}
	if len(matches) > 1 {
		for _, top := range prior {
			var inside []string
			for _, m := range matches {
				if _, ok := relToRoot(top, m); ok {
					inside = append(inside, m)
				}
			}
			if len(inside) > 0 {
				matches = inside
				break
			}
		}
	}
	return matches
}

// spotlightDirs asks Spotlight for directories named name under root. An
// unavailable or unindexed Spotlight (mdfind missing, indexing off, or a
// root like a temp dir that macOS never indexes) just yields nothing and
// the caller falls back to walking.
func spotlightDirs(ctx context.Context, root, name string) []string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name)
	cmd := exec.CommandContext(ctx, "mdfind", "-onlyin", root,
		fmt.Sprintf(`kMDItemFSName == "%s"`, escaped))
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var dirs []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" || filepath.Base(line) != name {
			continue
		}
		if isDir(line) {
			dirs = append(dirs, line)
		}
	}
	return dirs
}

// walkDirs breadth-first searches the seed directories for directories
// named name, giving up at the deadline so an unindexed search of a huge
// root stays bounded. All seeds advance through the queue together, so
// depth N of a later seed is probed alongside depth N of an earlier one
// rather than waiting for the earlier subtree to be exhausted; a visited
// set keeps overlapping seeds (the home directory inside the serve root)
// from being walked twice. A seed whose own basename matches counts as a
// find — the dragged folder may be the seed itself. Symlinks are not
// followed, and firmlink mirrors, mounted volumes, automounts, and the
// device tree are skipped so a root of / is neither traversed twice nor
// snagged on the network. The walk runs in its own goroutine because a
// single ReadDir can block indefinitely on a hostile mount; the timer,
// not the walker's own deadline check, bounds the caller.
func walkDirs(ctx context.Context, seeds []string, name string, budget time.Duration) []string {
	deadline := time.Now().Add(budget)
	skip := map[string]bool{
		"/System/Volumes": true,
		"/Volumes":        true,
		"/Network":        true,
		"/dev":            true,
		"/home":           true,
		"/net":            true,
	}
	finds := make(chan string, 64)
	go func() {
		defer close(finds)
		visited := map[string]bool{}
		report := func(p string) {
			select {
			case finds <- p:
			default: // collector gone or full; never block the walker
			}
		}
		var queue []string
		for _, seed := range seeds {
			if visited[seed] {
				continue
			}
			visited[seed] = true
			if filepath.Base(seed) == name {
				report(seed)
			}
			queue = append(queue, seed)
		}
		for len(queue) > 0 {
			if time.Now().After(deadline) || ctx.Err() != nil {
				return
			}
			dir := queue[0]
			queue = queue[1:]
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				child := filepath.Join(dir, e.Name())
				if skip[child] || visited[child] {
					continue
				}
				visited[child] = true
				if e.Name() == name {
					report(child)
				}
				queue = append(queue, child)
			}
		}
	}()

	timer := time.NewTimer(budget + time.Second)
	defer timer.Stop()
	var found []string
	for {
		select {
		case p, ok := <-finds:
			if !ok {
				return found
			}
			found = append(found, p)
		case <-timer.C:
			return found
		}
	}
}

func preventCaching(response, request http.Header) {
	response.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	response.Set("Pragma", "no-cache")
	response.Set("Expires", "0")

	request.Del("If-Modified-Since")
	request.Del("If-None-Match")
	request.Del("If-Match")
	request.Del("If-Unmodified-Since")
	request.Del("If-Range")
}

func requestName(urlPath string) string {
	name := strings.TrimPrefix(path.Clean("/"+urlPath), "/")
	if name == "" {
		return "."
	}
	return name
}

// docFormat marks legacy binary Word documents, which pandoc cannot read;
// they are converted to HTML by macOS's textutil first.
const docFormat = "textutil-doc"

// pandocFormats maps file extensions to the pandoc input format used to
// render them as HTML. Markdown's wikilinks_title_after_pipe makes
// [[name.md]] link like [name.md](name.md), with [[name.md|Title]] for
// custom link text. Its yaml_metadata_block is disabled because metadata
// lands raw in the HTML head (header-includes, css), which would bypass
// the output sanitization below; a front-matter block now shows as
// ordinary text.
var pandocFormats = map[string]string{
	".md":    "markdown+footnotes+lists_without_preceding_blankline+tex_math_single_backslash+gfm_auto_identifiers+autolink_bare_uris+emoji+wikilinks_title_after_pipe-yaml_metadata_block",
	".rst":   "rst",
	".ipynb": "ipynb",
	".doc":   docFormat,
	".docx":  "docx",
	".odt":   "odt",
	".rtf":   "rtf",
	".epub":  "epub",
}

// maxDocumentBytes caps how large a file gets rendered through pandoc:
// renderDocument reads the whole source into memory, and pandoc's timeout
// bounds time, not memory — so oversized documents (including a zip-bomb
// member named .md, whose fs size is its decompressed size) fall back to
// verbatim serving.
const maxDocumentBytes = 32 << 20

func (s fileServer) serveDocument(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, format string) {
	if info.Size() > maxDocumentBytes {
		s.serveRaw(w, r, name, info)
		return
	}
	release, ok := acquireHeavy(r.Context())
	if !ok {
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return
	}
	defer release()
	html, err := s.renderDocument(r.Context(), name, renderOptions{
		format:     format,
		standalone: true,
		toc:        r.URL.Query().Get("toc") == "1",
	})
	if err != nil {
		log.Printf("pandoc failed for %s: %v", name, err)
		if format != pandocFormats[".md"] {
			s.serveRaw(w, r, name, info)
			return
		}
		http.Error(w, "pandoc failed", http.StatusInternalServerError)
		return
	}

	outName := strings.TrimSuffix(path.Base(name), path.Ext(name)) + ".html"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, outName, info.ModTime(), bytes.NewReader(html))
}

type renderOptions struct {
	// format is the pandoc input format; empty means markdown.
	format string
	// standalone produces a complete styled document; otherwise pandoc emits a
	// body fragment for embedding (used for README previews in listings).
	standalone bool
	toc        bool
}

var pandocStyleArgs = []string{
	"-V", `mainfont=-apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif`,
	"-V", "monofont=ui-monospace, SFMono-Regular, Menlo, Consolas, monospace",
	"-V", "linkcolor=#0969da",
	"-V", "monobackgroundcolor=#f6f8fa",
	"-V", "maxwidth=42em",
}

func (s fileServer) renderDocument(ctx context.Context, name string, opts renderOptions) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Feed the source through stdin rather than as a file path so documents
	// work from any fs.FS, including the inside of archives.
	content, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		return nil, err
	}

	format := opts.format
	if format == "" {
		format = pandocFormats[".md"]
	}
	if format == pandocFormats[".md"] {
		content = repairPastedMath(content)
	}

	if format == docFormat {
		converted, err := docToHTML(ctx, content)
		if err != nil {
			return nil, err
		}
		content, format = converted, "html"
	}

	var header string
	if opts.standalone {
		var cleanup func()
		header, cleanup, err = writePandocHeader(s.stylesheetLinks(name))
		if err != nil {
			return nil, err
		}
		defer cleanup()
	}

	buildArgs := func(embed bool) []string {
		// --embed-resources inlines everything the page references, so the
		// MathJax src must then be a real file, not our URL path: point it at
		// a temp copy extracted from the binary's embedded assets.
		mathjax := "--mathjax=/" + assetPrefix + "/mathjax/tex-mml-chtml.js"
		if embed {
			if p, err := mathjaxFile(); err == nil {
				mathjax = "--mathjax=" + p
			}
		}

		args := []string{"-f", format, mathjax, "--reference-location=section"}
		if embed {
			args = append(args, "--embed-resources")
		}
		if opts.toc {
			args = append(args, "--toc", "--toc-depth=3")
		}
		if opts.standalone {
			args = append(args,
				"-s",
				// Reading from stdin leaves pandoc no filename to derive
				// <title> from (it would fall back to "-"); pagetitle sets
				// the title element without a visible title block.
				"-V", "pagetitle="+path.Base(name),
				"--include-in-header", header,
			)
			args = append(args, pandocStyleArgs...)
			// The healthz/version footer is appended after sanitization
			// (see below), not via pandoc's --include-after-body, so its
			// markup keeps its inline styles.
		}
		return args
	}

	// Binary formats carry their images internally (pandoc's media bag);
	// embed them as data URIs so they survive as a single HTML page. But
	// embedding fails hard when a document references a resource that no
	// longer exists, so fall back to a render with plain (possibly broken)
	// references rather than no render at all.
	embed := format != pandocFormats[".md"]
	out, err := runPandoc(ctx, s.pandoc, buildArgs(embed), content)
	if err != nil && embed {
		log.Printf("pandoc --embed-resources failed for %s, retrying without: %v", name, err)
		out, err = runPandoc(ctx, s.pandoc, buildArgs(false), content)
	}
	if err != nil {
		return nil, err
	}

	// Pandoc passes raw HTML from the source document straight through —
	// and these pages run on fb's origin, where script could read every
	// served file — so the output is sanitized before serving.
	out = sanitizeRendered(out, opts.standalone)
	// A repository's docs write /path for a file at the repository root, as
	// GitHub resolves it; point those links into the repository.
	out = mapBody(out, opts.standalone, func(body []byte) []byte {
		return s.resolveRootRelativeLinks(body, name)
	})

	// Markdown pages render clean, without the healthz/version footer that
	// closes every other page.
	if opts.standalone && format != pandocFormats[".md"] {
		if i := bytes.LastIndex(out, []byte("</body>")); i >= 0 {
			footer := append([]byte(pageFooter), out[i:]...)
			out = append(out[:i], footer...)
		}
	}
	return out, nil
}

// repairPastedMath restores TeX math mangled by chat UIs' copy-as-markdown
// (notably ChatGPT's copy button): display delimiters \[ and \] lose their
// backslashes and arrive as bare [ and ] lines, inline \(a_0\) becomes plain
// (a_0), paired subscript underscores are re-serialized as emphasis
// asterisks (p_{a} … s_{b} → p*{a} … s*{b}), and the \\ row breaks inside
// aligned environments collapse to a single trailing \. Ordinary markdown
// passes through untouched: the repair engages only when the document holds
// at least one bracket-delimited display block whose content looks like TeX,
// and only then are inline candidates converted as well.
func repairPastedMath(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	isMath := make([]bool, len(lines))
	inFence := false
	found := false
	for i := 0; i < len(lines); i++ {
		if isFenceLine(lines[i]) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		prefix, rest := quotePrefix(lines[i])
		trimmed := strings.TrimSpace(rest)
		if indentOf(rest) >= 4 { // indented code block, not math
			continue
		}
		// Single-line form: [ a = b ]
		if inner, ok := strings.CutPrefix(trimmed, "[ "); ok {
			if inner, ok := strings.CutSuffix(inner, " ]"); ok && texish(inner) {
				lines[i] = prefix + `\[ ` + repairTeX(inner) + ` \]`
				isMath[i] = true
				found = true
				continue
			}
		}
		if trimmed != "[" {
			continue
		}
		// Multi-line form: a lone [ line, TeX-looking content without blank
		// lines, then a lone ] line.
		end, texy := 0, false
		for j := i + 1; j < len(lines); j++ {
			_, r := quotePrefix(lines[j])
			r = strings.TrimSpace(r)
			if r == "" {
				break
			}
			if r == "]" {
				end = j
				break
			}
			texy = texy || texish(r)
		}
		if end == 0 || !texy {
			continue
		}
		lines[i] = prefix + `\[`
		for j := i + 1; j < end; j++ {
			p, r := quotePrefix(lines[j])
			lines[j] = p + repairTeX(r)
			isMath[j] = true
		}
		p, _ := quotePrefix(lines[end])
		lines[end] = p + `\]`
		isMath[i], isMath[end] = true, true
		found = true
		i = end
	}
	if !found {
		return content
	}
	inFence = false
	for i, line := range lines {
		if isFenceLine(line) {
			inFence = !inFence
			continue
		}
		if inFence || isMath[i] {
			continue
		}
		lines[i] = repairInlineMath(line)
	}
	return []byte(strings.Join(lines, "\n"))
}

func isFenceLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
}

// quotePrefix splits a line into its leading blockquote markers and the rest,
// so math inside blockquotes can be repaired in place.
func quotePrefix(line string) (prefix, rest string) {
	i := 0
	for i < len(line) {
		j := i
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j < len(line) && line[j] == '>' {
			i = j + 1
			continue
		}
		break
	}
	return line[:i], line[i:]
}

func indentOf(s string) int {
	return len(s) - len(strings.TrimLeft(s, " \t"))
}

func texish(s string) bool {
	return strings.ContainsAny(s, `\_^`)
}

// repairTeX undoes the copy mangling inside a display-math line: emphasis
// asterisks back to subscript underscores, and a collapsed trailing \ back
// to the \\ row break that aligned environments need.
func repairTeX(s string) string {
	s = strings.ReplaceAll(s, "*{", "_{")
	if strings.HasSuffix(s, `\`) && !strings.HasSuffix(s, `\\`) {
		s += `\`
	}
	return s
}

// repairInlineMath converts parenthesized spans that look like TeX —
// (a_0), (s_A), (a_{n+1}=F(s_A,a_n)) — into \(…\) inline math. Only
// space-free spans qualify, so prose parentheticals survive; an opener
// directly preceded by a letter, digit, ] or \ is left alone (function
// calls like F(s_A), link targets, already-valid math), as are code spans.
func repairInlineMath(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		c := line[i]
		if c == '`' {
			end := strings.IndexByte(line[i+1:], '`')
			if end < 0 {
				b.WriteString(line[i:])
				break
			}
			b.WriteString(line[i : i+end+2])
			i += end + 2
			continue
		}
		if c == '(' && !inlineOpenBlocked(line, i) {
			if inner, close, ok := balancedParens(line, i); ok && inlineTeXish(inner) {
				b.WriteString(`\(` + strings.ReplaceAll(inner, "*{", "_{") + `\)`)
				i = close + 1
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func inlineOpenBlocked(line string, i int) bool {
	if i == 0 {
		return false
	}
	switch c := line[i-1]; {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == ']', c == '\\':
		return true
	}
	return false
}

func balancedParens(s string, open int) (inner string, close int, ok bool) {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], i, true
			}
		}
	}
	return "", 0, false
}

// inlineTeXish reports whether a parenthesized span reads as inline math: a
// lone variable letter, or a space-free run of TeX-safe characters that uses
// at least one of \ _ ^. Dots are excluded so file names like (main_test.go)
// stay prose.
func inlineTeXish(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t") {
		return false
	}
	if len(s) == 1 {
		c := s[0]
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	if !strings.ContainsAny(s, `\_^`) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte(`\_^{}()+-=,*`, c) >= 0:
		default:
			return false
		}
	}
	return true
}

// docToHTML converts a legacy binary Word document to HTML with macOS's
// built-in textutil.
func docToHTML(ctx context.Context, doc []byte) ([]byte, error) {
	textutil, err := exec.LookPath("textutil")
	if err != nil {
		return nil, fmt.Errorf(".doc conversion needs textutil: %w", err)
	}

	cmd := exec.CommandContext(ctx, textutil, "-stdin", "-stdout", "-format", "doc", "-convert", "html")
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = bytes.NewReader(doc)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("textutil: %s: %w", msg, err)
	}
	return out, nil
}

func runPandoc(ctx context.Context, pandoc string, args []string, input []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, pandoc, args...)
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = bytes.NewReader(input)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s: %w", msg, err)
	}
	return out, nil
}

// documentPolicy is the bluemonday policy applied to pandoc's HTML output.
// It keeps document markup — headings with their anchor ids, footnotes,
// tables, task lists, MathJax spans, images — and strips anything active:
// script and style elements, event handlers, style attributes, and links
// whose scheme is not http/https/mailto.
var documentPolicy = newDocumentPolicy()

func newDocumentPolicy() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements(
		"a", "abbr", "blockquote", "br", "caption", "cite", "code", "col",
		"colgroup", "dd", "del", "details", "dfn", "div", "dl", "dt", "em",
		"figcaption", "figure", "footer", "h1", "h2", "h3", "h4", "h5", "h6",
		"header", "hr", "img", "input", "ins", "kbd", "li", "mark", "nav",
		"ol", "p", "pre", "q", "s", "samp", "section", "small", "span",
		"strong", "sub", "summary", "sup", "table", "tbody", "td", "tfoot",
		"th", "thead", "tr", "ul", "var",
	)
	// ids and classes are how pandoc marks up heading anchors, footnotes,
	// and MathJax spans; they carry no active content.
	p.AllowAttrs("id", "class").Globally()
	p.AllowAttrs("href", "title").OnElements("a")
	p.RequireParseableURLs(true)
	p.AllowURLSchemes("http", "https", "mailto")
	p.AllowRelativeURLs(true) // documents link to sibling files and #anchors
	p.AllowAttrs("src", "alt", "title").OnElements("img")
	// HTML image dimensions are non-negative integers in CSS pixels. Keep
	// these inert attributes without permitting arbitrary inline styles.
	p.AllowAttrs("width", "height").Matching(regexp.MustCompile(`^[0-9]+$`)).OnElements("img")
	p.AllowDataURIImages() // --embed-resources inlines document images
	// Task lists render as disabled checkboxes.
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("disabled", "checked").OnElements("input")
	return p
}

var bodyTagRE = regexp.MustCompile(`(?i)<body[^>]*>`)

// sanitizeRendered strips active content from pandoc's HTML output. A
// standalone page is sanitized between its body tags only: the head carries
// server-generated content (page styles, the MathJax config, the
// drag-and-drop script) that must survive. Output without a recognizable
// body is sanitized whole, as a fragment.
func sanitizeRendered(out []byte, standalone bool) []byte {
	return mapBody(out, standalone, documentPolicy.SanitizeBytes)
}

// mapBody applies fn to the content between a standalone page's body tags,
// or to the whole of a fragment or of a page without a recognizable body.
func mapBody(out []byte, standalone bool, fn func([]byte) []byte) []byte {
	if !standalone {
		return fn(out)
	}
	open := bodyTagRE.FindIndex(out)
	closing := bytes.LastIndex(out, []byte("</body>"))
	if open == nil || closing < open[1] {
		return fn(out)
	}
	mapped := make([]byte, 0, len(out))
	mapped = append(mapped, out[:open[1]]...)
	mapped = append(mapped, fn(out[open[1]:closing])...)
	return append(mapped, out[closing:]...)
}

var (
	mathjaxOnce sync.Once
	mathjaxPath string
	mathjaxErr  error
)

// mathjaxFile extracts the embedded MathJax bundle to a temp file, once per
// process, for pandoc --embed-resources to inline into rendered pages.
func mathjaxFile() (string, error) {
	mathjaxOnce.Do(func() {
		data, err := embeddedAssets.ReadFile("assets/mathjax/tex-mml-chtml.js")
		if err != nil {
			mathjaxErr = err
			return
		}
		f, err := os.CreateTemp("", "fb-mathjax-*.js")
		if err != nil {
			mathjaxErr = err
			return
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			mathjaxErr = err
			return
		}
		mathjaxErr = f.Close()
		mathjaxPath = f.Name()
	})
	return mathjaxPath, mathjaxErr
}

// stylesheetLinks returns URL paths of every .fb.css found between the
// filesystem root and the markdown file's directory, outermost first.
func (s fileServer) stylesheetLinks(name string) []string {
	var dirs []string
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		dirs = append(dirs, dir)
	}
	dirs = append(dirs, ".")

	var hrefs []string
	for i := len(dirs) - 1; i >= 0; i-- {
		cssPath := path.Join(dirs[i], localCSSName)
		if info, err := fs.Stat(s.fsys, cssPath); err == nil && !info.IsDir() {
			hrefs = append(hrefs, (&url.URL{Path: s.base + "/" + cssPath}).String())
		}
	}
	return hrefs
}

// writePandocHeader writes the shared header include, followed by stylesheet
// links for any .fb.css files so they can override the built-in styles.
// (pandoc's --css links land before header-includes, which would invert the
// cascade — hence emitting the link tags here instead.)
func writePandocHeader(stylesheets []string) (string, func(), error) {
	f, err := os.CreateTemp("", "fb-pandoc-header-*.html")
	if err != nil {
		return "", func() {}, err
	}

	cleanup := func() {
		if err := os.Remove(f.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove temp pandoc header %s: %v", f.Name(), err)
		}
	}

	var content strings.Builder
	content.WriteString(pandocHeader)
	for _, href := range stylesheets {
		fmt.Fprintf(&content, "<link rel=\"stylesheet\" href=\"%s\">\n", href)
	}

	if _, err := f.WriteString(content.String()); err != nil {
		name := f.Name()
		_ = f.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("write %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}

	return f.Name(), cleanup, nil
}

// videoExts lists video types shown on a player page with file details; the
// browser's decoder reports duration and dimensions client-side.
var videoExts = map[string]bool{
	".m4v":  true,
	".mov":  true,
	".mp4":  true,
	".webm": true,
}

func (s fileServer) serveVideo(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	rawHref := (&url.URL{Path: path.Base(name), RawQuery: "raw=1"}).String()
	page := imagePage{
		Title:   path.Base(name),
		Crumbs:  s.breadcrumbs(path.Dir(name)),
		RawHref: rawHref,
		Src:     rawHref,
	}
	page.Rows = append(page.Rows,
		kvRow{K: "file size", V: fmt.Sprintf("%s (%d bytes)", humanSize(info.Size()), info.Size())})
	if !info.ModTime().IsZero() {
		page.Rows = append(page.Rows, kvRow{K: "modified", V: info.ModTime().Format("2006-01-02 15:04:05")})
	}
	if mt := mime.TypeByExtension(strings.ToLower(path.Ext(viewName(name)))); mt != "" {
		page.Rows = append(page.Rows, kvRow{K: "format", V: mt})
	}

	var buf bytes.Buffer
	if err := videoTemplate.Execute(&buf, page); err != nil {
		log.Printf("render video %s: %v", name, err)
		http.Error(w, "cannot render video page", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "index.html", info.ModTime(), bytes.NewReader(buf.Bytes()))
}

var videoTemplate = template.Must(template.New("video").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  /* The window sets the display size, not the movie's native dimensions:
     the player spans the window below the nav and the picture scales (up
     or down, aspect preserved) to fit inside it. */
  video.subject {
    display: block;
    width: 100%;
    height: calc(100vh - 9rem);
    height: calc(100dvh - 9rem);
    object-fit: contain;
    border: 1px solid #d0d7de;
    border-radius: 6px;
    background: #000;
  }
  table.kv { border-collapse: collapse; font-size: 0.85rem; margin-top: 1rem; }
  table.kv td { padding: 0.25rem 1.25rem 0.25rem 0; vertical-align: top; }
  table.kv td.k { color: #57606a; white-space: nowrap; }
</style>
` + dropJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a></nav>
<video class="subject" controls preload="metadata" src="{{.Src}}"></video>
<table class="kv" id="vmeta">
{{range .Rows}}<tr><td class="k">{{.K}}</td><td>{{.V}}</td></tr>
{{end}}</table>
<script>
document.querySelector("video").addEventListener("loadedmetadata", function () {
  var v = this, t = document.getElementById("vmeta");
  function row(k, val) {
    var tr = t.insertRow();
    var td = tr.insertCell(); td.className = "k"; td.textContent = k;
    tr.insertCell().textContent = val;
  }
  if (isFinite(v.duration)) {
    var s = Math.round(v.duration);
    row("duration", Math.floor(s / 60) + ":" + ("0" + (s % 60)).slice(-2) + " (" + v.duration.toFixed(2) + " s)");
  }
  if (v.videoWidth) row("dimensions", v.videoWidth + " × " + v.videoHeight);
});
</script>
` + pageFooter + `</body>
</html>
`))

// audioExts lists audio types shown on a player page with file details and
// whatever tags the file carries; the audio itself is fetched as a
// subresource, which gets the raw bytes as usual.
var audioExts = map[string]bool{
	".aac":  true,
	".flac": true,
	".m4a":  true,
	".mp3":  true,
	".ogg":  true,
	".wav":  true,
}

// audioMIMEs covers audio types Go's mime package may not know.
var audioMIMEs = map[string]string{
	".aac":  "audio/aac",
	".flac": "audio/flac",
	".m4a":  "audio/mp4",
	".mp3":  "audio/mpeg",
	".ogg":  "audio/ogg",
	".wav":  "audio/wav",
}

// maxAudioTagBytes caps how much of an archive-backed audio file is read
// for tags; on-disk files are opened in place and have no cap.
const maxAudioTagBytes = 30 << 20

// maxArtBytes caps embedded cover art inlined into the page as a data URI.
const maxArtBytes = 2 << 20

// audioPage feeds audioTemplate: the player, optional cover art (a data
// URI), and the key/value readout.
type audioPage struct {
	Title   string
	Crumbs  []crumb
	RawHref string
	Src     string
	Art     template.URL
	Rows    []kvRow
}

// serveAudio shows an inline player with file details beneath it, plus the
// tags (title, artist, album, …) and cover art when the file carries them
// — read in pure Go by dhowden/tag; duration fills in from the browser's
// own decoder, so no external tool is needed.
func (s fileServer) serveAudio(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	rawHref := (&url.URL{Path: path.Base(name), RawQuery: "raw=1"}).String()
	page := audioPage{
		Title:   path.Base(name),
		Crumbs:  s.breadcrumbs(path.Dir(name)),
		RawHref: rawHref,
		Src:     rawHref,
	}
	ext := strings.ToLower(path.Ext(viewName(name)))
	page.Rows = append(page.Rows,
		kvRow{K: "file size", V: fmt.Sprintf("%s (%d bytes)", humanSize(info.Size()), info.Size())})
	if !info.ModTime().IsZero() {
		page.Rows = append(page.Rows, kvRow{K: "modified", V: info.ModTime().Format("2006-01-02 15:04:05")})
	}
	mt := mime.TypeByExtension(ext)
	if mt == "" {
		mt = audioMIMEs[ext]
	}
	if mt != "" {
		page.Rows = append(page.Rows, kvRow{K: "format", V: mt})
	}
	s.audioTagRows(name, info, &page)

	var buf bytes.Buffer
	if err := audioTemplate.Execute(&buf, page); err != nil {
		log.Printf("render audio %s: %v", name, err)
		http.Error(w, "cannot render audio page", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "index.html", info.ModTime(), bytes.NewReader(buf.Bytes()))
}

// audioTagRows appends the file's tags to the readout and inlines cover
// art. Tag reading needs a seeker: on-disk files are opened in place;
// archive-backed ones are read into memory below a cap. Any failure just
// leaves the page tagless — the player and file details always work.
func (s fileServer) audioTagRows(name string, info fs.FileInfo, page *audioPage) {
	var src io.ReadSeeker
	if s.dir != "" {
		f, err := os.Open(filepath.Join(s.dir, filepath.FromSlash(name)))
		if err != nil {
			return
		}
		defer f.Close()
		src = f
	} else {
		if info.Size() > maxAudioTagBytes {
			return
		}
		data, err := fs.ReadFile(s.fsys, name)
		if err != nil {
			return
		}
		src = bytes.NewReader(data)
	}

	meta, err := tag.ReadFrom(src)
	if err != nil {
		return // untagged or unrecognized: fine
	}
	add := func(k, v string) {
		if v != "" {
			page.Rows = append(page.Rows, kvRow{K: k, V: v})
		}
	}
	add("title", meta.Title())
	add("artist", meta.Artist())
	add("album", meta.Album())
	if a := meta.AlbumArtist(); a != "" && a != meta.Artist() {
		add("album artist", a)
	}
	if y := meta.Year(); y != 0 {
		add("year", strconv.Itoa(y))
	}
	add("genre", meta.Genre())
	if n, total := meta.Track(); n != 0 {
		v := strconv.Itoa(n)
		if total != 0 {
			v = fmt.Sprintf("%d of %d", n, total)
		}
		add("track", v)
	}
	add("composer", meta.Composer())

	if pic := meta.Picture(); pic != nil && len(pic.Data) > 0 && len(pic.Data) <= maxArtBytes &&
		strings.HasPrefix(pic.MIMEType, "image/") {
		page.Art = template.URL("data:" + pic.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(pic.Data))
	}
}

var audioTemplate = template.Must(template.New("audio").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  img.art {
    display: block;
    max-height: 40vh;
    max-width: 100%;
    border: 1px solid #d0d7de;
    border-radius: 6px;
    margin-bottom: 1rem;
  }
  audio.subject { display: block; width: 100%; }
  table.kv { border-collapse: collapse; font-size: 0.85rem; margin-top: 1rem; }
  table.kv td { padding: 0.25rem 1.25rem 0.25rem 0; vertical-align: top; }
  table.kv td.k { color: #57606a; white-space: nowrap; }
</style>
` + dropJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a></nav>
{{if .Art}}<img class="art" src="{{.Art}}" alt="cover art">
{{end}}<audio class="subject" controls preload="metadata" src="{{.Src}}"></audio>
<table class="kv" id="ameta">
{{range .Rows}}<tr><td class="k">{{.K}}</td><td>{{.V}}</td></tr>
{{end}}</table>
<script>
document.querySelector("audio").addEventListener("loadedmetadata", function () {
  if (!isFinite(this.duration)) return;
  var t = document.getElementById("ameta");
  var s = Math.round(this.duration);
  var tr = t.insertRow();
  var td = tr.insertCell(); td.className = "k"; td.textContent = "duration";
  tr.insertCell().textContent = Math.floor(s / 60) + ":" + ("0" + (s % 60)).slice(-2) + " (" + this.duration.toFixed(2) + " s)";
});
</script>
` + pageFooter + `</body>
</html>
`))

// imageExts lists image types shown on a viewer page with a technical
// readout (dimensions, file size, EXIF) beneath the image. The image itself
// is fetched as a subresource, which gets the raw bytes as usual.
var imageExts = map[string]bool{
	".bmp":  true,
	".gif":  true,
	".heic": true,
	".heif": true,
	".jpeg": true,
	".jpg":  true,
	".png":  true,
	".tif":  true,
	".tiff": true,
	".webp": true,
}

// isHEIC reports whether name is a HEIC/HEIF image, which browsers other
// than Safari cannot display and Go cannot decode: both the page's preview
// and its metadata come from a JPEG conversion via macOS's sips.
func isHEIC(name string) bool {
	switch strings.ToLower(path.Ext(viewName(name))) {
	case ".heic", ".heif":
		return true
	}
	return false
}

// needsJPEGPreview reports whether an image must be converted for display:
// browsers cannot show HEIC or TIFF inline.
func needsJPEGPreview(name string) bool {
	switch strings.ToLower(path.Ext(viewName(name))) {
	case ".heic", ".heif", ".tif", ".tiff":
		return true
	}
	return false
}

var (
	heicCacheOnce sync.Once
	heicCachePath string
	heicCacheErr  error
)

// heicJPEG converts a HEIC file to JPEG with sips (which preserves EXIF,
// including GPS) and returns the path of the converted file, cached per
// (path, size, mtime) so repeat views are instant.
func (s fileServer) heicJPEG(ctx context.Context, name string, info fs.FileInfo) (string, error) {
	release, ok := acquireHeavy(ctx)
	if !ok {
		return "", fmt.Errorf("server busy: %w", ctx.Err())
	}
	defer release()

	heicCacheOnce.Do(func() {
		heicCachePath, heicCacheErr = os.MkdirTemp("", "fb-heic-")
	})
	if heicCacheErr != nil {
		return "", heicCacheErr
	}

	key := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d",
		s.displayPath(name), info.Size(), info.ModTime().UnixNano())))
	out := filepath.Join(heicCachePath, fmt.Sprintf("%x.jpg", key[:12]))
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}

	sips, err := exec.LookPath("sips")
	if err != nil {
		return "", fmt.Errorf("heic conversion needs sips: %w", err)
	}

	in := filepath.Join(s.dir, filepath.FromSlash(name))
	if s.dir == "" { // archive-backed: sips needs a real file
		data, err := fs.ReadFile(s.fsys, name)
		if err != nil {
			return "", err
		}
		tmp, err := os.CreateTemp(heicCachePath, "in-*.heic")
		if err != nil {
			return "", err
		}
		_, err = tmp.Write(data)
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		defer os.Remove(tmp.Name())
		if err != nil {
			return "", err
		}
		in = tmp.Name()
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Convert into a temp file and rename, so a concurrent reader of the
	// cache path never sees a partial JPEG.
	tmp, err := os.CreateTemp(heicCachePath, "out-*.jpg")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	cmd := exec.CommandContext(ctx, sips, "-s", "format", "jpeg", in, "--out", tmpName)
	cmd.WaitDelay = 5 * time.Second
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("sips: %s: %w", strings.TrimSpace(string(outBytes)), err)
	}
	if err := os.Rename(tmpName, out); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	return out, nil
}

// serveHEICPreview streams the JPEG conversion, used as the <img> source on
// HEIC viewer pages.
func (s fileServer) serveHEICPreview(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	out, err := s.heicJPEG(r.Context(), name, info)
	if err != nil {
		log.Printf("heic preview %s: %v", name, err)
		s.serveRaw(w, r, name, info)
		return
	}
	f, err := os.Open(out)
	if err != nil {
		http.Error(w, "cannot read preview", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeContent(w, r, "preview.jpg", info.ModTime(), f)
}

// maxImageMetaBytes bounds how much of an image is read for metadata;
// dimensions and EXIF live near the start of the file.
const maxImageMetaBytes = 32 << 20

func (s fileServer) serveImage(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	heic := isHEIC(name)
	preview := needsJPEGPreview(name)

	var data []byte
	if heic {
		// Metadata (dimensions, EXIF, GPS) comes from the JPEG conversion,
		// which sips carries over from the original. (TIFFs keep their
		// original bytes here: Go reads TIFF metadata natively.)
		out, err := s.heicJPEG(r.Context(), name, info)
		if err != nil {
			log.Printf("heic %s: %v", name, err)
			s.serveRaw(w, r, name, info)
			return
		}
		if data, err = os.ReadFile(out); err != nil {
			http.Error(w, "cannot read preview", http.StatusInternalServerError)
			return
		}
	} else {
		f, err := s.fsys.Open(name)
		if err != nil {
			http.Error(w, "cannot read file", http.StatusInternalServerError)
			return
		}
		data, err = io.ReadAll(io.LimitReader(f, maxImageMetaBytes))
		f.Close()
		if err != nil {
			http.Error(w, "cannot read file", http.StatusInternalServerError)
			return
		}
	}

	rawHref := (&url.URL{Path: path.Base(name), RawQuery: "raw=1"}).String()
	page := imagePage{
		Title:   path.Base(name),
		Crumbs:  s.breadcrumbs(path.Dir(name)),
		RawHref: rawHref,
		Src:     rawHref,
	}
	if preview {
		page.Src = (&url.URL{Path: path.Base(name), RawQuery: "jpeg=1"}).String()
	}
	add := func(k, v string) {
		if v != "" {
			page.Rows = append(page.Rows, kvRow{K: k, V: v})
		}
	}

	add("file size", fmt.Sprintf("%s (%d bytes)", humanSize(info.Size()), info.Size()))
	if !info.ModTime().IsZero() {
		add("modified", info.ModTime().Format("2006-01-02 15:04:05"))
	}
	mimeType := mime.TypeByExtension(strings.ToLower(path.Ext(viewName(name))))
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if !heic {
			mimeType = "image/" + format // from actual content, not the extension
		}
		add("dimensions", fmt.Sprintf("%d × %d (%.1f MP)", cfg.Width, cfg.Height,
			float64(cfg.Width)*float64(cfg.Height)/1e6))
	}
	if heic {
		mimeType = "image/heic"
	}
	if preview {
		add("preview", "converted to JPEG with sips")
	}
	add("format", mimeType)

	var lat, long float64
	var hasGPS bool
	page.Exif, lat, long, hasGPS = exifRows(data)
	if hasGPS {
		page.Map = osmMap(lat, long)
		page.MapHref = fmt.Sprintf("https://www.openstreetmap.org/?mlat=%.6f&mlon=%.6f#map=16/%.6f/%.6f",
			lat, long, lat, long)
		page.AppleMaps = fmt.Sprintf("https://maps.apple.com/?ll=%.6f,%.6f", lat, long)
	}

	var buf bytes.Buffer
	if err := imageTemplate.Execute(&buf, page); err != nil {
		log.Printf("render image %s: %v", name, err)
		http.Error(w, "cannot render image page", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "index.html", info.ModTime(), bytes.NewReader(buf.Bytes()))
}

// exifWalkFunc adapts a function to goexif's Walker interface.
type exifWalkFunc func(name exif.FieldName, tag *exiftiff.Tag) error

func (f exifWalkFunc) Walk(name exif.FieldName, tag *exiftiff.Tag) error {
	return f(name, tag)
}

// exifRows extracts every readable EXIF field, sorted by name, with a
// friendly GPS coordinate row (and the decoded position) when present.
// goexif is unmaintained and panics on some crafted EXIF; a bad image
// simply shows no EXIF block.
func exifRows(data []byte) (rows []kvRow, lat, long float64, hasGPS bool) {
	defer func() { _ = recover() }()

	x, err := exif.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, false
	}

	x.Walk(exifWalkFunc(func(field exif.FieldName, tag *exiftiff.Tag) error {
		if field == "MakerNote" || strings.HasSuffix(string(field), "IFDPointer") {
			return nil // opaque vendor blob / internal file offsets
		}
		v := tag.String()
		if sv, err := tag.StringVal(); err == nil {
			v = strings.TrimSpace(sv)
		}
		v = strings.Trim(v, `"`)
		v = formatExifValue(field, v)
		if v == "" || len(v) > 150 {
			return nil
		}
		rows = append(rows, kvRow{K: string(field), V: v})
		return nil
	}))
	sort.Slice(rows, func(i, j int) bool { return rows[i].K < rows[j].K })

	if lat, long, err = x.LatLong(); err == nil {
		hasGPS = true
		rows = append([]kvRow{{K: "GPS position", V: fmt.Sprintf("%.6f, %.6f", lat, long)}}, rows...)
	}
	return rows, lat, long, hasGPS
}

// formatExifValue makes the common photography tags read naturally instead
// of as raw rationals: f/7.1 rather than 71/10.
func formatExifValue(field exif.FieldName, v string) string {
	switch field {
	case "FNumber":
		if f, ok := ratFloat(v); ok {
			return fmt.Sprintf("f/%.1f", f)
		}
	case "FocalLength":
		if f, ok := ratFloat(v); ok {
			return fmt.Sprintf("%g mm", f)
		}
	case "ExposureTime":
		return v + " s"
	case "ExposureBiasValue":
		if f, ok := ratFloat(v); ok {
			return fmt.Sprintf("%g EV", f)
		}
	case "DigitalZoomRatio", "MaxApertureValue", "ApertureValue", "ShutterSpeedValue", "BrightnessValue":
		if f, ok := ratFloat(v); ok {
			return fmt.Sprintf("%.4g", f)
		}
	}
	return v
}

// ratFloat parses an EXIF rational like "71/10".
func ratFloat(v string) (float64, bool) {
	num, den, ok := strings.Cut(v, "/")
	if !ok {
		return 0, false
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || d == 0 {
		return 0, false
	}
	return n / d, true
}

type imagePage struct {
	Title     string
	Crumbs    []crumb
	RawHref   string
	Src       string
	Rows      []kvRow
	Exif      []kvRow
	Map       *mapView
	MapHref   string
	AppleMaps string
}

// mapView is a 3×3 grid of OpenStreetMap raster tiles with a dot positioned
// at the photo's GPS coordinates — plain images, no scripts or iframes.
type mapView struct {
	Rows       [][]string // tile URLs
	DotX, DotY int        // dot position within the grid, in pixels
}

func osmMap(lat, long float64) *mapView {
	const zoom = 15
	const tile = 256
	n := math.Exp2(zoom)
	xt := (long + 180) / 360 * n
	latRad := lat * math.Pi / 180
	yt := (1 - math.Log(math.Tan(latRad)+1/math.Cos(latRad))/math.Pi) / 2 * n
	if math.IsNaN(yt) || math.IsInf(yt, 0) || yt < 1 || yt > n-2 || xt < 1 || xt > n-2 {
		return nil
	}

	x0, y0 := int(xt)-1, int(yt)-1
	m := &mapView{
		DotX: int((xt - float64(x0)) * tile),
		DotY: int((yt - float64(y0)) * tile),
	}
	for dy := range 3 {
		var row []string
		for dx := range 3 {
			row = append(row, fmt.Sprintf("https://tile.openstreetmap.org/%d/%d/%d.png", zoom, x0+dx, y0+dy))
		}
		m.Rows = append(m.Rows, row)
	}
	return m
}

type kvRow struct {
	K, V string
}

var imageTemplate = template.Must(template.New("image").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  /* The window sets the display size, not the image's native dimensions:
     the frame spans the window below the nav and the picture scales (up or
     down, aspect preserved) to fit inside it. */
  img.subject {
    display: block;
    width: 100%;
    height: calc(100vh - 9rem);
    height: calc(100dvh - 9rem);
    object-fit: contain;
    border: 1px solid #d0d7de;
    border-radius: 6px;
    background:
      repeating-conic-gradient(#f0f0f0 0% 25%, #fff 0% 50%) 0 0/20px 20px; /* checkerboard shows transparency */
  }
  h2.sheet { font-size: 1rem; margin: 1.5rem 0 0.4rem; }
  table.kv { border-collapse: collapse; font-size: 0.85rem; }
  table.kv td { padding: 0.25rem 1.25rem 0.25rem 0; vertical-align: top; }
  table.kv td.k { color: #57606a; white-space: nowrap; }
  div.map {
    position: relative;
    width: 768px;
    max-width: 100%;
    overflow: hidden;
    line-height: 0;
    border: 1px solid #d0d7de;
    border-radius: 6px;
  }
  div.map .maprow { white-space: nowrap; }
  div.map .dot {
    position: absolute;
    width: 14px;
    height: 14px;
    margin: -7px 0 0 -7px;
    background: #f85149;
    border: 2px solid #fff;
    border-radius: 50%;
    box-shadow: 0 0 4px rgba(0,0,0,0.5);
  }
  p.summary { color: #57606a; font-size: 0.85rem; }
</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a></nav>
<img class="subject" src="{{.Src}}" alt="{{.Title}}">
<table class="kv">
{{range .Rows}}<tr><td class="k">{{.K}}</td><td>{{.V}}</td></tr>
{{end}}</table>
{{if .Exif}}<h2 class="sheet">exif</h2>
<table class="kv">
{{range .Exif}}<tr><td class="k">{{.K}}</td><td>{{.V}}</td></tr>
{{end}}</table>
{{end}}{{if .Map}}<h2 class="sheet">location</h2>
<div class="map">
{{range .Map.Rows}}<div class="maprow">{{range .}}<img src="{{.}}" width="256" height="256" alt="">{{end}}</div>
{{end}}<div class="dot" style="left:{{.Map.DotX}}px;top:{{.Map.DotY}}px"></div>
</div>
<p class="summary"><a href="{{.MapHref}}">OpenStreetMap</a> &middot; <a href="{{.AppleMaps}}">Apple Maps</a> &middot; map data &copy; OpenStreetMap contributors</p>
{{end}}` + pageFooter + `</body>
</html>
`))

// highlightable reports whether a browser navigation to name gets the
// highlighted source view: any file Chroma has a lexer for, unless another
// viewer owns its type (see ownedElsewhere). Subresource fetches and
// non-browser clients (see wantsDocument), plus anything requested with
// ?raw=1, get the file verbatim, so .fb.css and stylesheets referenced by
// served HTML keep working as real stylesheets. A name Chroma claims exactly,
// such as CMakeLists.txt, is source even when its extension belongs elsewhere.
func highlightable(name string) bool {
	base := path.Base(viewName(name))
	if chromaExactNames[base] {
		return true
	}
	return !ownedElsewhere(name) && sourceLexer(base) != nil
}

// ownedElsewhere reports whether name's type has a viewer other than the
// source view, or is deliberately shown some other way: .html and .svg render
// in the browser, and .txt reads better as plain prose. Chroma has lexers for
// several of these (.md, .csv, .json, .html, .typ, ...), but they keep their
// own viewers.
func ownedElsewhere(name string) bool {
	ext := strings.ToLower(path.Ext(viewName(name)))
	if _, ok := pandocFormats[ext]; ok {
		return true
	}
	switch ext {
	case ".eml", ".plist", ".json", ".typ", ".html", ".htm", ".svg", ".txt":
		return true
	}
	return tableDelims[ext] != 0 || isBinaryFormat(name) || isGoModFile(name) || isICalendar(name)
}

// chromaExactNames holds the literal filenames (globs without wildcards) that
// Chroma's lexers claim, such as Dockerfile, CMakeLists.txt, and .zshrc.
var chromaExactNames = func() map[string]bool {
	names := map[string]bool{}
	for _, lexer := range lexers.GlobalLexerRegistry.Lexers {
		for _, glob := range lexer.Config().Filenames {
			if !strings.ContainsAny(glob, `*?[\`) {
				names[glob] = true
			}
		}
	}
	return names
}()

// sourceLexer picks the lexer for a file name, or nil when there is none.
// Chroma tells some languages apart by case (.C is C++, .c is C), so the name
// is matched as written before lowercased, since fb ignores case elsewhere.
// Chroma's Match tries every pattern of every lexer, a few milliseconds a
// call, so answers are remembered by name; the cache is emptied rather than
// allowed to grow without bound.
func sourceLexer(name string) chroma.Lexer {
	base := path.Base(viewName(name))
	if cached, ok := lexerCache.Load(base); ok {
		lexer, _ := cached.(chroma.Lexer)
		return lexer
	}
	lexer := matchLexer(base)
	if lexerCacheSize.Add(1) > maxLexerCache {
		lexerCache.Clear()
		lexerCacheSize.Store(1)
	}
	lexerCache.Store(base, lexer)
	return lexer
}

var (
	lexerCache     sync.Map // base name → chroma.Lexer, or nil for none
	lexerCacheSize atomic.Int64
)

const maxLexerCache = 4096

func matchLexer(base string) chroma.Lexer {
	ext := strings.ToLower(path.Ext(base))
	if ext == ".asm" {
		return assemblyLexer
	}
	if alias, ok := forcedLexers[ext]; ok {
		if forced := lexers.Get(alias); forced != nil {
			return forced
		}
	}
	if lexer := lexers.Match(base); lexer != nil {
		return lexer
	}
	return lexers.Match(strings.ToLower(base))
}

// maxHighlightBytes caps how large a file gets the highlighted treatment;
// anything bigger is served verbatim rather than ballooning into huge HTML.
const maxHighlightBytes = 2 << 20

func (s fileServer) serveSource(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		s.serveRaw(w, r, name, info)
		return
	}

	src, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}
	// Extensions are not proof of text: Chroma claims .mo, .sig, and .core,
	// which are just as often compiled catalogs, signatures, and core dumps.
	if !isNumberableText(src) {
		s.serveRaw(w, r, name, info)
		return
	}

	s.renderSourcePage(w, r, name, info, path.Base(viewName(name)), string(src))
}

// serveJSON shows a JSON file highlighted, pretty-printing it only when it is
// minified onto one line: a formatted file keeps its own line numbers, so #L42
// matches line 42 on disk. Content that does not parse as a single JSON value
// (syntax errors, concatenated values) shows as-is; files too large to highlight
// display as plain text rather than downloading under their application/json
// type.
func (s fileServer) serveJSON(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.serveRaw(w, r, name, info)
		return
	}

	data, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	if isMinifiedJSON(data) {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, data, "", "  "); err == nil {
			data = pretty.Bytes()
		}
	}

	s.renderSourcePage(w, r, name, info, path.Base(viewName(name)), string(data))
}

// serveTypst shows a Typst file reformatted by typstyle and highlighted.
// Without typstyle installed the file shows as written; erroneous sources
// need no fallback because typstyle passes them through unchanged.
func (s fileServer) serveTypst(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.serveRaw(w, r, name, info)
		return
	}

	data, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	if formatted, err := typstyleFormat(r.Context(), data); err == nil {
		data = formatted
	}

	s.renderSourcePage(w, r, name, info, path.Base(viewName(name)), string(data))
}

func typstyleFormat(ctx context.Context, data []byte) ([]byte, error) {
	typstyle, err := exec.LookPath("typstyle")
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, typstyle)
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = bytes.NewReader(data)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("typstyle: %s: %w", msg, err)
	}
	return out, nil
}

// servePlist shows a property list as syntax-highlighted XML, converting
// binary plists with macOS's plutil first.
func (s fileServer) servePlist(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		s.serveRaw(w, r, name, info)
		return
	}

	data, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	if converted, err := plistToXML(r.Context(), data); err == nil {
		data = converted
	} else if bytes.HasPrefix(data, []byte("bplist")) {
		// Binary and unconvertible (plutil missing or file corrupt):
		// nothing sensible to show.
		log.Printf("convert plist %s: %v", name, err)
		s.serveRaw(w, r, name, info)
		return
	}

	s.renderSourcePage(w, r, name, info, "plist.xml", string(data))
}

func plistToXML(ctx context.Context, data []byte) ([]byte, error) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, plutil, "-convert", "xml1", "-o", "-", "-")
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = bytes.NewReader(data)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("plutil: %s: %w", msg, err)
	}
	return out, nil
}

// renderSourcePage shows src as a highlighted source view, lexed by
// lexName's extension (which may differ from name when the content was
// converted, as with binary plists).
func (s fileServer) renderSourcePage(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, lexName, src string) {
	code, err := highlightSource(lexName, src)
	if err != nil {
		log.Printf("highlight failed for %s: %v", name, err)
		s.serveRaw(w, r, name, info)
		return
	}

	page := sourcePage{
		Title:   path.Base(name),
		Crumbs:  s.breadcrumbs(path.Dir(name)),
		RawHref: (&url.URL{Path: path.Base(name), RawQuery: "raw=1"}).String(),
		AltHref: lineViewAltHref(r, name),
		Code:    code,
	}

	var buf bytes.Buffer
	if err := sourceTemplate.Execute(&buf, page); err != nil {
		log.Printf("render source %s: %v", name, err)
		http.Error(w, "cannot render source", http.StatusInternalServerError)
		return
	}

	outName := strings.TrimSuffix(path.Base(name), path.Ext(name)) + ".html"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, outName, info.ModTime(), bytes.NewReader(buf.Bytes()))
}

// codeStyle is the github style with Error tokens neutralized to plain
// text: files a lexer only partially understands (unusual dialects like
// plan9 assembly, embedded DSLs) should degrade to uncolored text rather
// than fill the page with red boxes.
var codeStyle = func() *chroma.Style {
	builder := styles.Get("github").Builder()
	builder.Add(chroma.Error, "#1f2328")
	s, err := builder.Build()
	if err != nil {
		return styles.Get("github")
	}
	return s
}()

// forcedLexers overrides chroma's filename matching where its default guess
// fits poorly (.s spans many assembler dialects, and the generic GAS lexer
// degrades better than ArmAsm) or where chroma has no match at all (.mf jar
// manifests are key: value pairs the properties lexer colors well). Chroma
// breaks ties between lexers sharing an extension arbitrarily, and its content
// analysers do not tell these apart, so the common meaning on a Mac is pinned:
// .m is Objective-C rather than Mathematica, and .fs is F# rather than Forth
// (which keeps .fth and .frt).
var forcedLexers = map[string]string{
	".fs": "fsharp",
	".m":  "objective-c",
	".mf": "properties",
	".s":  "gas",
}

func highlightSource(filename, src string) (template.HTML, error) {
	return highlightLines(filename, src, 1)
}

// highlightLines is highlightSource for text starting at line firstLine of its
// file, so line numbers and anchors stay those of the whole file.
func highlightLines(filename, src string, firstLine int) (template.HTML, error) {
	lexer := sourceLexer(filename)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	lexer = chroma.Coalesce(lexer)

	iterator, err := lexer.Tokenise(nil, src)
	if err != nil {
		return "", err
	}

	formatter := chromahtml.New(
		chromahtml.WithLineNumbers(true),
		chromahtml.WithLinkableLineNumbers(true, "L"),
		chromahtml.BaseLineNumber(firstLine),
		chromahtml.TabWidth(4),
	)

	var buf bytes.Buffer
	if err := formatter.Format(&buf, codeStyle, iterator); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

type sourcePage struct {
	Title   string
	Crumbs  []crumb
	RawHref string
	AltHref string // the file's rendered view, when this page replaced it
	Code    template.HTML
	Window  *sourceWindow // set when Code holds only part of the file
}

// sourceWindow describes a partial source page. Earlier and Later are the lines
// just outside it, or zero at either end of the file.
type sourceWindow struct {
	From, To, Earlier, Later int
}

var sourceTemplate = template.Must(template.New("source").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0 auto;
    max-width: 70em;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  nav a.raw.alt { margin-right: 0.75rem; }
  div.source {
    border: 1px solid #d0d7de;
    border-radius: 6px;
    overflow-x: auto;
    background-color: #fff;
  }
  div.source pre {
    margin: 0;
    padding: 0.75rem 0;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    line-height: 1.45;
  }
` + lineAnchorCSS + `</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a>{{if .AltHref}}<a class="raw alt" href="{{.AltHref}}">rendered</a>{{end}}</nav>
{{with .Window}}<p class="line-window">Showing lines {{.From}}&ndash;{{.To}} of this file.{{if .Earlier}}<a href="#L{{.Earlier}}">Earlier lines</a>{{end}}{{if .Later}}<a href="#L{{.Later}}">Later lines</a>{{end}}</p>
{{end}}<div class="source"{{if .Window}} data-windowed{{end}}>
{{.Code}}
</div>
` + lineAnchorJS + pageFooter + `</body>
</html>
`))

// Go module files — go.mod, go.work, go.sum — render as structured pages
// parsed by golang.org/x/mod/modfile, the go command's own parser, with
// every module path linked to its pkg.go.dev page at that exact version.
// go.mod and go.work then show their canonically formatted source (the
// layout go mod edit -fmt writes), since comments live only there.

// isGoModFile reports whether name is one of the go command's module files.
func isGoModFile(name string) bool {
	switch path.Base(viewName(name)) {
	case "go.mod", "go.work", "go.sum", "go.work.sum":
		return true
	}
	return false
}

type modPage struct {
	Title    string
	Crumbs   []crumb
	RawHref  string
	Heading  string // the module path, or the file's name when it has none
	Facts    []modFact
	Sections []modSection
	Source   template.HTML
}

type modFact struct{ Key, Value string }

type modSection struct {
	Title string
	Count int
	Rows  [][]modCell
}

type modCell struct {
	Text  string
	Href  string // linked when set
	Class string
}

func (p *modPage) addSection(title string, rows [][]modCell) {
	if len(rows) > 0 {
		p.Sections = append(p.Sections, modSection{Title: title, Count: len(rows), Rows: rows})
	}
}

func (s fileServer) serveGoMod(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.serveRaw(w, r, name, info)
		return
	}

	data, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	base := path.Base(viewName(name))
	var page modPage
	switch base {
	case "go.mod":
		page, err = s.goModPage(name, data)
	case "go.work":
		page, err = s.goWorkPage(name, data)
	default:
		page = goSumPage(data)
	}
	if err != nil {
		// Unparseable: show it as written, with line numbers to find the
		// problem by.
		log.Printf("parse %s: %v", name, err)
		s.renderSourcePage(w, r, name, info, "go.mod.txt", string(data))
		return
	}

	page.Title = path.Base(name)
	page.Crumbs = s.breadcrumbs(path.Dir(name))
	page.RawHref = (&url.URL{Path: path.Base(name), RawQuery: "raw=1"}).String()
	if page.Heading == "" {
		page.Heading = base
	}

	var buf bytes.Buffer
	if err := modTemplate.Execute(&buf, page); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "cannot render module file", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, base+".html", info.ModTime(), bytes.NewReader(buf.Bytes()))
}

// goModPage lays out a go.mod: identity facts, then requirements split
// direct from indirect, then the rarer directives.
func (s fileServer) goModPage(name string, data []byte) (modPage, error) {
	// Strict parsing: the lax variant is for dependencies and drops the
	// main-module directives (toolchain, replace, exclude, tool) this page
	// exists to show. A directive newer than this build of x/mod is a parse
	// error, and the file then shows as plain source instead.
	f, err := modfile.Parse(name, data, nil)
	if err != nil {
		return modPage{}, err
	}

	var page modPage
	if f.Module != nil {
		page.Heading = f.Module.Mod.Path
		if f.Module.Deprecated != "" {
			page.Facts = append(page.Facts, modFact{"deprecated", f.Module.Deprecated})
		}
	}
	page.Facts = append(page.Facts, versionFacts(f.Go, f.Toolchain, f.Godebug)...)

	var direct, indirect [][]modCell
	for _, req := range f.Require {
		if req.Indirect {
			indirect = append(indirect, moduleCells(req.Mod))
		} else {
			direct = append(direct, moduleCells(req.Mod))
		}
	}
	page.addSection("Direct dependencies", direct)
	page.addSection("Indirect dependencies", indirect)
	page.addSection("Replacements", s.replaceRows(f.Replace))

	var rows [][]modCell
	for _, ex := range f.Exclude {
		rows = append(rows, moduleCells(ex.Mod))
	}
	page.addSection("Exclusions", rows)

	rows = nil
	for _, ret := range f.Retract {
		versions := ret.Low
		if ret.High != ret.Low {
			versions = "[" + ret.Low + ", " + ret.High + "]"
		}
		rows = append(rows, []modCell{{Text: versions, Class: "ver"}, {Text: ret.Rationale, Class: "dim"}})
	}
	page.addSection("Retractions", rows)

	rows = nil
	for _, tool := range f.Tool {
		rows = append(rows, []modCell{{Text: tool.Path, Href: pkgGoDevHref(tool.Path, "")}})
	}
	page.addSection("Tools", rows)

	rows = nil
	for _, ig := range f.Ignore {
		rows = append(rows, []modCell{{Text: ig.Path}})
	}
	page.addSection("Ignored", rows)

	page.Source = formattedModSource(f.Syntax)
	return page, nil
}

// goWorkPage lays out a go.work: its use directives link to the workspace
// modules' directories within the browser.
func (s fileServer) goWorkPage(name string, data []byte) (modPage, error) {
	wf, err := modfile.ParseWork(name, data, nil)
	if err != nil {
		return modPage{}, err
	}

	page := modPage{Facts: versionFacts(wf.Go, wf.Toolchain, wf.Godebug)}
	var rows [][]modCell
	for _, use := range wf.Use {
		rows = append(rows, []modCell{
			{Text: use.Path, Href: s.localDirHref(use.Path)},
			{Text: use.ModulePath, Class: "dim"},
		})
	}
	page.addSection("Modules", rows)
	page.addSection("Replacements", s.replaceRows(wf.Replace))
	page.Source = formattedModSource(wf.Syntax)
	return page, nil
}

// goSumPage tabulates go.sum's "module version hash" lines, one row each,
// the module linked at that version. The /go.mod suffix that marks a
// go.mod-only hash stays visible in the version column. Lines of any other
// shape (there should be none) show verbatim.
func goSumPage(data []byte) modPage {
	var rows [][]modCell
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		switch len(fields) {
		case 0:
		case 3:
			rows = append(rows, []modCell{
				{Text: fields[0], Href: pkgGoDevHref(fields[0], strings.TrimSuffix(fields[1], "/go.mod"))},
				{Text: fields[1], Class: "ver"},
				{Text: fields[2], Class: "hash"},
			})
		default:
			rows = append(rows, []modCell{{Text: strings.TrimSpace(line), Class: "dim"}})
		}
	}

	var page modPage
	page.addSection("Checksums", rows)
	return page
}

func versionFacts(g *modfile.Go, tc *modfile.Toolchain, debug []*modfile.Godebug) []modFact {
	var facts []modFact
	if g != nil {
		facts = append(facts, modFact{"go", g.Version})
	}
	if tc != nil {
		facts = append(facts, modFact{"toolchain", tc.Name})
	}
	for _, d := range debug {
		facts = append(facts, modFact{"godebug", d.Key + "=" + d.Value})
	}
	return facts
}

// moduleCells is a module's row: its path linked to pkg.go.dev at that
// version, then the version.
func moduleCells(m module.Version) []modCell {
	return []modCell{
		{Text: m.Path, Href: pkgGoDevHref(m.Path, m.Version)},
		{Text: m.Version, Class: "ver"},
	}
}

// pkgGoDevHref links a module (or package) path on pkg.go.dev, pinned to
// version when given.
func pkgGoDevHref(modPath, version string) string {
	p := "/" + modPath
	if version != "" {
		p += "@" + version
	}
	return (&url.URL{Scheme: "https", Host: "pkg.go.dev", Path: p}).String()
}

// replaceRows renders replace directives as old ⇒ new. A replacement by
// directory (no version) links into the browser itself.
func (s fileServer) replaceRows(replaces []*modfile.Replace) [][]modCell {
	var rows [][]modCell
	for _, rep := range replaces {
		row := []modCell{
			{Text: rep.Old.Path, Href: pkgGoDevHref(rep.Old.Path, rep.Old.Version)},
			{Text: rep.Old.Version, Class: "ver"},
			{Text: "⇒", Class: "arrow"},
		}
		if rep.New.Version == "" {
			row = append(row, modCell{Text: rep.New.Path, Href: s.localDirHref(rep.New.Path)}, modCell{})
		} else {
			row = append(row, moduleCells(rep.New)...)
		}
		rows = append(rows, row)
	}
	return rows
}

// localDirHref links a directory named in a module file. Relative paths
// resolve against the file's own URL (its directory); absolute ones link
// only when they fall under the served root, and never from inside an
// archive, where there is no root to compare against.
func (s fileServer) localDirHref(dir string) string {
	if !strings.HasPrefix(dir, "/") {
		return (&url.URL{Path: path.Clean(dir) + "/"}).String()
	}
	if s.dir == "" {
		return ""
	}
	rel, err := filepath.Rel(s.dir, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	if rel == "." {
		return "/"
	}
	return "/" + (&url.URL{Path: filepath.ToSlash(rel) + "/"}).String()
}

// formattedModSource shows the file in the go command's canonical layout,
// with line numbers but no coloring (the .txt name picks chroma's
// plaintext lexer): a go.mod's structure is already in the tables above,
// and the source is there for its comments.
func formattedModSource(syntax *modfile.FileSyntax) template.HTML {
	code, err := highlightSource("go.mod.txt", string(modfile.Format(syntax)))
	if err != nil {
		return ""
	}
	return code
}

var modTemplate = template.Must(template.New("mod").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0 auto;
    max-width: 70em;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  h1 {
    margin: 0 0 0.5rem;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 1.3rem;
    font-weight: 600;
    overflow-wrap: anywhere;
  }
  table.kv { border-collapse: collapse; font-size: 0.85rem; }
  table.kv td { padding: 0.25rem 1.25rem 0.25rem 0; vertical-align: top; }
  table.kv td.k { color: #57606a; white-space: nowrap; }
  h2 { margin: 1.75rem 0 0.5rem; font-size: 1rem; font-weight: 600; }
  h2 span.count { margin-left: 0.4rem; color: #57606a; font-weight: 400; }
  div.mods { overflow-x: auto; }
  table.mods {
    border-collapse: collapse;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    line-height: 1.45;
  }
  table.mods td { padding: 0.15rem 1.25rem 0.15rem 0; vertical-align: baseline; white-space: nowrap; }
  table.mods td.ver, table.mods td.hash, table.mods td.arrow { color: #57606a; }
  table.mods td.dim { color: #8c959f; }
  div.source {
    border: 1px solid #d0d7de;
    border-radius: 6px;
    overflow-x: auto;
    background-color: #fff;
  }
  div.source pre {
    margin: 0;
    padding: 0.75rem 0;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    line-height: 1.45;
  }
` + lineAnchorCSS + `</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a></nav>
<h1>{{.Heading}}</h1>
{{if .Facts}}<table class="kv">
{{range .Facts}}<tr><td class="k">{{.Key}}</td><td>{{.Value}}</td></tr>
{{end}}</table>
{{end}}{{range .Sections}}<h2>{{.Title}}<span class="count">{{.Count}}</span></h2>
<div class="mods"><table class="mods">
{{range .Rows}}<tr>{{range .}}<td{{with .Class}} class="{{.}}"{{end}}>{{if .Href}}<a href="{{.Href}}">{{.Text}}</a>{{else}}{{.Text}}{{end}}</td>{{end}}</tr>
{{end}}</table></div>
{{end}}{{if .Source}}<h2>Source</h2>
<div class="source">
{{.Source}}
</div>
` + lineAnchorJS + `{{end}}` + pageFooter + `</body>
</html>
`))

// iCalendar files (.ics) — invitations, cancellations, replies, exported
// calendars and subscribed feeds — render as event cards: when, in the
// reader's local time with the event's own zone alongside where it
// differs; where; who, with each attendee's response; the description;
// reminders; and the recurrence rule in words. The parser is a small
// tolerant reading of RFC 5545: lines unfold, split into name, parameters
// and value, and nest by BEGIN/END; anything else is skipped rather than
// fatal, since files in the wild come from every calendar program ever
// written. Nothing is hidden: each card ends with every property of its
// component, and the whole source follows the cards.

func isICalendar(name string) bool {
	return strings.EqualFold(path.Ext(viewName(name)), ".ics")
}

type icalProp struct {
	Name   string              // upper-cased
	Params map[string][]string // upper-cased names; values in written order
	Value  string              // as written, escapes intact
}

// param returns a parameter's first value, or "".
func (p icalProp) param(name string) string {
	if v := p.Params[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// text is the value with RFC 5545 TEXT escapes undone.
func (p icalProp) text() string { return icalUnescape(p.Value) }

func (p *icalProp) addParam(name, value string) {
	if p.Params == nil {
		p.Params = map[string][]string{}
	}
	p.Params[name] = append(p.Params[name], value)
}

type icalComponent struct {
	Name     string
	Props    []icalProp
	Children []*icalComponent
}

func (c *icalComponent) prop(name string) *icalProp {
	for i := range c.Props {
		if c.Props[i].Name == name {
			return &c.Props[i]
		}
	}
	return nil
}

func (c *icalComponent) props(name string) []icalProp {
	var out []icalProp
	for _, p := range c.Props {
		if p.Name == name {
			out = append(out, p)
		}
	}
	return out
}

// text is the unescaped, trimmed value of the first property of that
// name, or "".
func (c *icalComponent) text(name string) string {
	if p := c.prop(name); p != nil {
		return strings.TrimSpace(p.text())
	}
	return ""
}

// parseICalendar reads content lines into a component tree. The returned
// root holds the top-level components (normally one VCALENDAR) plus any
// stray properties outside them. An END that matches nothing is ignored;
// a component left unclosed simply ends with the file.
func parseICalendar(src string) *icalComponent {
	root := &icalComponent{}
	stack := []*icalComponent{root}
	for _, line := range unfoldICalendar(src) {
		p, ok := parseICalendarLine(line)
		if !ok {
			continue
		}
		cur := stack[len(stack)-1]
		switch p.Name {
		case "BEGIN":
			child := &icalComponent{Name: strings.ToUpper(strings.TrimSpace(p.Value))}
			cur.Children = append(cur.Children, child)
			stack = append(stack, child)
		case "END":
			name := strings.ToUpper(strings.TrimSpace(p.Value))
			for i := len(stack) - 1; i > 0; i-- {
				if stack[i].Name == name {
					stack = stack[:i]
					break
				}
			}
		default:
			cur.Props = append(cur.Props, p)
		}
	}
	return root
}

// unfoldICalendar splits src into logical lines: a physical line starting
// with a space or tab continues the previous one. Line endings may be
// CRLF (the standard) or bare LF; a leading BOM is dropped.
func unfoldICalendar(src string) []string {
	src = strings.TrimPrefix(src, "\uFEFF")
	var lines []string
	for line := range strings.Lines(src) {
		line = strings.TrimRight(line, "\r\n")
		if len(lines) > 0 && len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			lines[len(lines)-1] += line[1:]
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// parseICalendarLine splits a content line — NAME;PARAM=a,"b;c":value —
// into its parts. Names are upper-cased and quoted parameter values lose
// their quotes. A line with no colon (blank lines, junk) is not a content
// line.
func parseICalendarLine(line string) (icalProp, bool) {
	i := strings.IndexAny(line, ";:")
	if i <= 0 {
		return icalProp{}, false
	}
	p := icalProp{Name: strings.ToUpper(strings.TrimSpace(line[:i]))}
	for line[i] == ';' {
		// A parameter runs to the next ; or :, its values separated by
		// commas, each optionally double-quoted (quotes may enclose ; : ,).
		i++
		eq := strings.IndexAny(line[i:], "=;:")
		if eq < 0 {
			return icalProp{}, false
		}
		name := strings.ToUpper(strings.TrimSpace(line[i : i+eq]))
		i += eq
		if line[i] != '=' {
			// A bare parameter (vCalendar 1.0 wrote ;QUOTED-PRINTABLE):
			// keep it, valueless.
			p.addParam(name, "")
			continue
		}
		i++
		for {
			var val string
			if i < len(line) && line[i] == '"' {
				end := strings.IndexByte(line[i+1:], '"')
				if end < 0 {
					val, i = line[i+1:], len(line)
				} else {
					val, i = line[i+1:i+1+end], i+2+end
				}
			} else {
				end := strings.IndexAny(line[i:], ",;:")
				if end < 0 {
					val, i = line[i:], len(line)
				} else {
					val, i = line[i:i+end], i+end
				}
			}
			p.addParam(name, icalUnescapeParam(val))
			if i < len(line) && line[i] == ',' {
				i++
				continue
			}
			break
		}
		if i >= len(line) {
			return icalProp{}, false
		}
		if line[i] != ';' && line[i] != ':' {
			// Stray characters after a closing quote: skip to the next
			// delimiter rather than give up on the line.
			k := strings.IndexAny(line[i:], ";:")
			if k < 0 {
				return icalProp{}, false
			}
			i += k
		}
	}
	p.Value = line[i+1:]
	return p, true
}

// icalUnescape undoes TEXT escaping: \n and \N are newlines; \\ \, and \;
// are the literal characters. Other backslashes stay as written.
func icalUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n', 'N':
				b.WriteByte('\n')
			case '\\', ',', ';':
				b.WriteByte(s[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// icalTextList splits a comma-separated TEXT value (CATEGORIES, RESOURCES)
// at its unescaped commas, unescaping each item.
func icalTextList(s string) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			cur.WriteByte(s[i])
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
		case ',':
			out = append(out, strings.TrimSpace(icalUnescape(cur.String())))
			cur.Reset()
		default:
			cur.WriteByte(s[i])
		}
	}
	out = append(out, strings.TrimSpace(icalUnescape(cur.String())))
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

var icalParamUnescaper = strings.NewReplacer("^^", "^", "^n", "\n", "^'", `"`)

// icalUnescapeParam undoes the RFC 6868 caret escapes a parameter value
// may carry.
func icalUnescapeParam(s string) string {
	if !strings.Contains(s, "^") {
		return s
	}
	return icalParamUnescaper.Replace(s)
}

// icalTime is a DATE or DATE-TIME value together with what is known about
// its zone.
type icalTime struct {
	Time     time.Time
	DateOnly bool   // a DATE: Time holds its midnight, zone irrelevant
	Exact    bool   // a known instant: UTC, a resolved TZID, or floating read as local
	Floating bool   // written with no zone at all, so shown without one
	Label    string // an unresolved TZID: Time holds the wall clock as written
}

// display is the moment to print and the zone label to print after it.
func (t icalTime) display(local *time.Location) (time.Time, string) {
	switch {
	case t.DateOnly:
		return t.Time, ""
	case !t.Exact:
		return t.Time, t.Label
	case t.Floating:
		return t.Time.In(local), ""
	}
	d := t.Time.In(local)
	return d, d.Format("MST")
}

// sortKey orders times chronologically, reading wall-clock values as local.
func (t icalTime) sortKey(local *time.Location) int64 {
	if t.Exact {
		return t.Time.Unix()
	}
	w := t.Time
	return time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), 0, local).Unix()
}

// icalZones resolves TZID parameters, remembering each answer, and holds
// the calendar-wide zone context: the reader's local zone, and the zone
// floating times are read in when the calendar names one (X-WR-TIMEZONE).
type icalZones struct {
	local    *time.Location
	floating *time.Location
	byID     map[string]*time.Location
	alias    map[string]string // TZID → IANA name, from VTIMEZONE X-LIC-LOCATION
}

func newICalZones(local *time.Location) *icalZones {
	return &icalZones{local: local, byID: map[string]*time.Location{}, alias: map[string]string{}}
}

func (z *icalZones) lookup(tzid string) *time.Location {
	if loc, ok := z.byID[tzid]; ok {
		return loc
	}
	loc := loadICalZone(tzid)
	if loc == nil {
		if alias := z.alias[tzid]; alias != "" {
			loc = loadICalZone(alias)
		}
	}
	z.byID[tzid] = loc
	return loc
}

// loadICalZone maps a TZID to a location: an IANA name directly, or the
// Area/City tail of a prefixed one like /mozilla.org/20050126_1/America/New_York.
// Names the zone database doesn't know (Windows names such as "Eastern
// Standard Time") yield nil, and their times show as written.
func loadICalZone(name string) *time.Location {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	if i := strings.LastIndex(name, "/"); i > 0 {
		if j := strings.LastIndex(name[:i], "/"); j >= 0 {
			if loc, err := time.LoadLocation(name[j+1:]); err == nil {
				return loc
			}
		}
	}
	return nil
}

func (z *icalZones) parseTime(p *icalProp) (icalTime, bool) {
	if p == nil {
		return icalTime{}, false
	}
	return z.parseTimeValue(strings.TrimSpace(p.Value), p.param("TZID"))
}

// parseTimeValue reads one DATE (20260922) or DATE-TIME (20260922T140000,
// with Z for UTC) value. tzid is the property's TZID parameter, if any.
func (z *icalZones) parseTimeValue(v, tzid string) (icalTime, bool) {
	if len(v) == 8 {
		t, err := time.ParseInLocation("20060102", v, time.UTC)
		if err != nil {
			return icalTime{}, false
		}
		return icalTime{Time: t, DateOnly: true}, true
	}
	if strings.HasSuffix(v, "Z") {
		t, err := time.ParseInLocation("20060102T150405Z", v, time.UTC)
		if err != nil {
			return icalTime{}, false
		}
		return icalTime{Time: t, Exact: true}, true
	}
	t, err := time.ParseInLocation("20060102T150405", v, time.UTC)
	if err != nil {
		if t, err = time.ParseInLocation("20060102T1504", v, time.UTC); err != nil {
			return icalTime{}, false
		}
	}
	wall := func(loc *time.Location) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
	}
	if tzid != "" {
		if loc := z.lookup(tzid); loc != nil {
			return icalTime{Time: wall(loc), Exact: true}, true
		}
		return icalTime{Time: t, Label: tzid}, true
	}
	if z.floating != nil {
		return icalTime{Time: wall(z.floating), Exact: true}, true
	}
	return icalTime{Time: wall(z.local), Exact: true, Floating: true}, true
}

// times reads a property whose value may list several dates (EXDATE,
// RDATE), in order, skipping any that don't parse.
func (z *icalZones) times(p icalProp) []icalTime {
	var out []icalTime
	for _, v := range strings.Split(p.Value, ",") {
		if t, ok := z.parseTimeValue(strings.TrimSpace(v), p.param("TZID")); ok {
			out = append(out, t)
		}
	}
	return out
}

const (
	icalDateFmt  = "Mon, Jan 2, 2006"
	icalClockFmt = "3:04 PM"
)

// icalStamp prints one moment in full: "Tue, Sep 22, 2026, 2:00 PM EDT".
func icalStamp(t icalTime, local *time.Location) string {
	d, zone := t.display(local)
	if t.DateOnly {
		return d.Format(icalDateFmt)
	}
	s := d.Format(icalDateFmt) + ", " + d.Format(icalClockFmt)
	if zone != "" {
		s += " " + zone
	}
	return s
}

// icalWhen prints an event's span, and separately the same span in the
// event's own zone when that differs from the reader's.
func icalWhen(start, end *icalTime, local *time.Location) (when, note string) {
	switch {
	case start == nil && end == nil:
		return "", ""
	case start == nil:
		return "ends " + icalStamp(*end, local), ""
	case start.DateOnly:
		s := start.Time
		if end != nil && end.DateOnly {
			// DTEND on an all-day event is exclusive: the morning after.
			if e := end.Time.AddDate(0, 0, -1); e.After(s) {
				return icalDateRange(s, e) + " · all day", ""
			}
		}
		return s.Format(icalDateFmt) + " · all day", ""
	}

	s, zone := start.display(local)
	if zone != "" {
		zone = " " + zone
	}
	switch {
	case end == nil || end.DateOnly:
		when = s.Format(icalDateFmt) + ", " + s.Format(icalClockFmt) + zone
	default:
		e, _ := end.display(local)
		if s.Year() == e.Year() && s.YearDay() == e.YearDay() {
			when = s.Format(icalDateFmt) + ", " + s.Format(icalClockFmt) + " – " + e.Format(icalClockFmt) + zone
		} else {
			when = s.Format(icalDateFmt) + ", " + s.Format(icalClockFmt) + " – " + e.Format(icalDateFmt) + ", " + e.Format(icalClockFmt) + zone
		}
	}

	if loc := start.Time.Location(); start.Exact && !start.Floating && loc != time.UTC {
		_, here := s.Zone()
		_, there := start.Time.Zone()
		if here != there {
			note = "In " + loc.String() + ": " + start.Time.Format(icalClockFmt)
			if end != nil && end.Exact && !end.DateOnly {
				note += " – " + end.Time.In(loc).Format(icalClockFmt)
			}
			note += " " + start.Time.Format("MST")
		}
	}
	return when, note
}

// icalDateRange prints an inclusive span of days, the year once when
// both ends share it.
func icalDateRange(s, e time.Time) string {
	if s.Year() == e.Year() {
		return s.Format("Mon, Jan 2") + " – " + e.Format(icalDateFmt)
	}
	return s.Format(icalDateFmt) + " – " + e.Format(icalDateFmt)
}

// parseICalDuration reads an RFC 5545 duration: [+-]P[nW][nD][T[nH][nM][nS]].
func parseICalDuration(s string) (time.Duration, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	neg := false
	switch {
	case strings.HasPrefix(s, "-"):
		neg, s = true, s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	if !strings.HasPrefix(s, "P") || len(s) == 1 {
		return 0, false
	}
	var d time.Duration
	var n int64
	digits, inTime, seen := false, false, false
	for _, c := range s[1:] {
		switch {
		case c >= '0' && c <= '9':
			n = n*10 + int64(c-'0')
			digits = true
			if n > 1e9 {
				return 0, false
			}
		case c == 'T':
			if digits {
				return 0, false
			}
			inTime = true
		default:
			if !digits {
				return 0, false
			}
			var unit time.Duration
			switch c {
			case 'W':
				unit = 7 * 24 * time.Hour
			case 'D':
				unit = 24 * time.Hour
			case 'H':
				unit = time.Hour
			case 'M':
				unit = time.Minute
			case 'S':
				unit = time.Second
			default:
				return 0, false
			}
			if (unit < 24*time.Hour) != inTime {
				return 0, false
			}
			d += time.Duration(n) * unit
			n, digits, seen = 0, false, true
		}
	}
	if digits || !seen {
		return 0, false
	}
	if neg {
		d = -d
	}
	return d, true
}

// humanICalDuration writes a (non-negative) duration in words: "1 hour
// 30 minutes", "2 weeks", "0 minutes".
func humanICalDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	secs := int64(d / time.Second)
	var parts []string
	add := func(n int64, unit string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s%s", n, unit, plural(int(n))))
		}
	}
	days, rest := secs/86400, secs%86400
	if days >= 7 && days%7 == 0 {
		add(days/7, "week")
	} else {
		add(days, "day")
	}
	add(rest/3600, "hour")
	add(rest%3600/60, "minute")
	add(rest%60, "second")
	if len(parts) == 0 {
		return "0 minutes"
	}
	return strings.Join(parts, " ")
}

var icalWeekdays = map[string]string{
	"SU": "Sunday", "MO": "Monday", "TU": "Tuesday", "WE": "Wednesday",
	"TH": "Thursday", "FR": "Friday", "SA": "Saturday",
}

// describeRRule writes a recurrence rule in words — "every 2 weeks on
// Tuesday and Thursday, 10 times" — given the event's start, which
// supplies the day a monthly or yearly rule leaves implicit. Rules using
// parts this doesn't cover (BYHOUR, BYWEEKNO, BYYEARDAY, …) report false,
// and are shown as written instead.
func describeRRule(rule string, start *icalTime, local *time.Location) (string, bool) {
	parts := map[string]string{}
	for _, kv := range strings.Split(rule, ";") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return "", false
		}
		parts[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	for k := range parts {
		switch k {
		case "FREQ", "INTERVAL", "COUNT", "UNTIL", "WKST", "BYDAY", "BYMONTHDAY", "BYMONTH", "BYSETPOS":
		default:
			return "", false
		}
	}

	freq := strings.ToUpper(parts["FREQ"])
	unit := map[string]string{
		"SECONDLY": "second", "MINUTELY": "minute", "HOURLY": "hour",
		"DAILY": "day", "WEEKLY": "week", "MONTHLY": "month", "YEARLY": "year",
	}[freq]
	if unit == "" {
		return "", false
	}
	interval := 1
	if s := parts["INTERVAL"]; s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return "", false
		}
		interval = n
	}

	var b strings.Builder
	if interval == 1 {
		b.WriteString("every " + unit)
	} else {
		fmt.Fprintf(&b, "every %d %ss", interval, unit)
	}

	if byDay := parts["BYDAY"]; byDay != "" {
		days, ok := describeICalByDay(byDay, parts["BYSETPOS"])
		if !ok {
			return "", false
		}
		switch {
		case freq == "WEEKLY" && interval == 1 && days == "weekdays":
			b.Reset()
			b.WriteString("every weekday")
		case freq == "WEEKLY" && interval == 1 && days == "every day":
			b.Reset()
			b.WriteString("every day")
		default:
			b.WriteString(" on " + days)
		}
	} else if parts["BYSETPOS"] != "" {
		return "", false
	}
	if byMonthDay := parts["BYMONTHDAY"]; byMonthDay != "" {
		var ords []string
		for _, s := range strings.Split(byMonthDay, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n == 0 || n > 31 || n < -31 {
				return "", false
			}
			ords = append(ords, icalOrdinalWord(n, "day"))
		}
		b.WriteString(" on the " + icalJoinAnd(ords))
	}
	if byMonth := parts["BYMONTH"]; byMonth != "" {
		var months []string
		for _, s := range strings.Split(byMonth, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n < 1 || n > 12 {
				return "", false
			}
			months = append(months, time.Month(n).String())
		}
		b.WriteString(" in " + icalJoinAnd(months))
	}
	if start != nil && parts["BYDAY"] == "" && parts["BYMONTHDAY"] == "" {
		// The start supplies what the rule leaves implicit.
		switch freq {
		case "WEEKLY":
			b.WriteString(" on " + start.Time.Weekday().String())
		case "MONTHLY":
			b.WriteString(" on the " + icalOrdinal(start.Time.Day()))
		case "YEARLY":
			if parts["BYMONTH"] == "" {
				b.WriteString(" on " + start.Time.Format("January 2"))
			} else {
				b.WriteString(" on the " + icalOrdinal(start.Time.Day()))
			}
		}
	}

	if s := parts["COUNT"]; s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return "", false
		}
		if n == 1 {
			b.WriteString(", once")
		} else {
			fmt.Fprintf(&b, ", %d times", n)
		}
	}
	if s := parts["UNTIL"]; s != "" {
		z := newICalZones(local)
		t, ok := z.parseTimeValue(s, "")
		if !ok {
			return "", false
		}
		d, _ := t.display(local)
		b.WriteString(", until " + d.Format("Jan 2, 2006"))
	}
	return b.String(), true
}

// describeICalByDay words a BYDAY list — "MO,WE,FR", "2TU", "-1FR" — with
// an optional BYSETPOS that picks one of the listed days' occurrences.
func describeICalByDay(list, setPos string) (string, bool) {
	var days []string
	ordinal := false
	seen := map[string]bool{}
	for _, item := range strings.Split(list, ",") {
		item = strings.ToUpper(strings.TrimSpace(item))
		if len(item) < 2 {
			return "", false
		}
		code := item[len(item)-2:]
		name, ok := icalWeekdays[code]
		if !ok {
			return "", false
		}
		seen[code] = true
		if n := item[:len(item)-2]; n != "" {
			k, err := strconv.Atoi(n)
			if err != nil || k == 0 {
				return "", false
			}
			name = icalOrdinalWord(k, name)
			ordinal = true
		}
		days = append(days, name)
	}
	weekdays := len(seen) == 5 && !seen["SA"] && !seen["SU"]
	if setPos != "" {
		k, err := strconv.Atoi(setPos)
		if err != nil || k == 0 || ordinal {
			return "", false
		}
		switch {
		case weekdays:
			return "the " + icalOrdinalWord(k, "weekday"), true
		case len(days) == 1:
			return "the " + icalOrdinalWord(k, days[0]), true
		}
		return "", false
	}
	switch {
	case ordinal:
		return "the " + icalJoinAnd(days), true
	case weekdays:
		return "weekdays", true
	case len(seen) == 7:
		return "every day", true
	}
	return icalJoinAnd(days), true
}

// icalOrdinalWord names the nth thing: "second Tuesday", "last Friday",
// "second-to-last day".
func icalOrdinalWord(n int, thing string) string {
	switch {
	case n == -1:
		return "last " + thing
	case n < -1:
		return icalOrdinal(-n) + "-to-last " + thing
	}
	if thing == "day" {
		return icalOrdinal(n)
	}
	return icalOrdinal(n) + " " + thing
}

func icalOrdinal(n int) string {
	switch n {
	case 1:
		return "first"
	case 2:
		return "second"
	case 3:
		return "third"
	case 4:
		return "fourth"
	case 5:
		return "fifth"
	}
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

// icalJoinAnd lists items as prose: "A", "A and B", "A, B and C".
func icalJoinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

var icalURLRE = regexp.MustCompile(`https?://[^\s<>"']+`)

// linkifyICalText escapes text for HTML and turns its http(s) URLs into
// links, leaving trailing punctuation outside the link.
func linkifyICalText(s string) template.HTML {
	var b strings.Builder
	last := 0
	for _, m := range icalURLRE.FindAllStringIndex(s, -1) {
		b.WriteString(template.HTMLEscapeString(s[last:m[0]]))
		u := s[m[0]:m[1]]
		// Trailing punctuation belongs to the sentence, not the link —
		// except a close paren that balances one inside the URL.
		end := len(u)
		for end > 0 {
			c := u[end-1]
			if c == ')' && strings.Count(u[:end], "(") >= strings.Count(u[:end], ")") {
				break
			}
			if !strings.ContainsRune(".,;:!?)", rune(c)) {
				break
			}
			end--
		}
		trimmed := u[:end]
		esc := template.HTMLEscapeString(trimmed)
		b.WriteString(`<a href="` + esc + `" target="_blank" rel="noopener">` + esc + `</a>`)
		b.WriteString(template.HTMLEscapeString(u[len(trimmed):]))
		last = m[1]
	}
	b.WriteString(template.HTMLEscapeString(s[last:]))
	return template.HTML(b.String())
}

// safeICalHref admits only web and mail links from a calendar's URI
// values, so a crafted file can't plant a javascript: link.
func safeICalHref(v string) string {
	u, err := url.Parse(v)
	if err != nil {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "mailto":
		return v
	}
	return ""
}

type icalFact struct{ Key, Value string }

type icalBadge struct{ Text, Class string }

type icalLink struct{ Text, Href string }

// icalPerson is an ORGANIZER or ATTENDEE, worded for display.
type icalPerson struct {
	Name   string
	Email  string // shown after the name, unless it is the name
	Href   string
	Role   string // chair, optional, room, …; "" for an ordinary required attendee
	Status string // their response, in words
	Mark   string // a glyph for the response
	Class  string // css class for the response
}

func icalPersonFrom(p icalProp) icalPerson {
	v := strings.TrimSpace(p.Value)
	person := icalPerson{Href: safeICalHref(v)}
	if strings.HasPrefix(strings.ToLower(v), "mailto:") {
		person.Email = v[len("mailto:"):]
	}
	person.Name = strings.TrimSpace(p.param("CN"))
	if person.Name == "" {
		person.Name = person.Email
	}
	if person.Name == "" {
		person.Name = v
	}
	if strings.EqualFold(person.Name, person.Email) {
		person.Email = ""
	}
	if n, _ := strconv.Atoi(p.param("X-NUM-GUESTS")); n > 0 {
		person.Name += fmt.Sprintf(" (+%d guest%s)", n, plural(n))
	}
	switch strings.ToUpper(p.param("CUTYPE")) {
	case "ROOM":
		person.Role = "room"
	case "RESOURCE":
		person.Role = "resource"
	case "GROUP":
		person.Role = "group"
	default:
		switch strings.ToUpper(p.param("ROLE")) {
		case "CHAIR":
			person.Role = "chair"
		case "OPT-PARTICIPANT":
			person.Role = "optional"
		case "NON-PARTICIPANT":
			person.Role = "non-participant"
		}
	}
	switch strings.ToUpper(p.param("PARTSTAT")) {
	case "ACCEPTED":
		person.Status, person.Mark, person.Class = "accepted", "✓", "accepted"
	case "DECLINED":
		person.Status, person.Mark, person.Class = "declined", "✗", "declined"
	case "TENTATIVE":
		person.Status, person.Mark, person.Class = "tentative", "?", "tentative"
	case "DELEGATED":
		person.Status, person.Mark, person.Class = "delegated", "→", "needs"
	case "NEEDS-ACTION":
		person.Status, person.Mark, person.Class = "awaiting reply", "·", "needs"
	case "COMPLETED":
		person.Status, person.Mark, person.Class = "completed", "✓", "accepted"
	case "IN-PROCESS":
		person.Status, person.Mark, person.Class = "in progress", "…", "tentative"
	}
	return person
}

type icalPropView struct{ Name, Params, Value string }

type icalCard struct {
	Title       string
	Short       string // the start, for the collapsed summary line
	Badges      []icalBadge
	When        string
	WhenNote    string
	Repeats     string
	Exceptions  string
	Extra       string // RDATE additions
	Location    template.HTML
	Organizer   *icalPerson
	Attendees   []icalPerson
	Description template.HTML
	Links       []icalLink
	Alarms      []string
	Facts       []icalFact
	Props       []icalPropView
	Open        bool

	sortKey  int64
	hasStart bool
}

// icalDateProps are the properties whose values are dates, shown formatted
// in the property tables.
var icalDateProps = map[string]bool{
	"DTSTART": true, "DTEND": true, "DTSTAMP": true, "CREATED": true, "LAST-MODIFIED": true,
	"RECURRENCE-ID": true, "DUE": true, "COMPLETED": true, "EXDATE": true, "RDATE": true,
}

// icalKinds names the component types that get cards, with their section
// titles; anything else not structural is an "other component".
var icalKinds = []struct{ name, title, untitled string }{
	{"VEVENT", "Events", "Untitled event"},
	{"VTODO", "To-dos", "Untitled to-do"},
	{"VJOURNAL", "Journal entries", "Untitled entry"},
	{"VFREEBUSY", "Free/busy", "Free/busy"},
}

func (z *icalZones) card(c *icalComponent) icalCard {
	card := icalCard{Title: c.text("SUMMARY")}
	if card.Title == "" {
		card.Title = c.Name
		for _, k := range icalKinds {
			if k.name == c.Name {
				card.Title = k.untitled
			}
		}
	}

	switch strings.ToUpper(c.text("STATUS")) {
	case "CANCELLED":
		card.Badges = append(card.Badges, icalBadge{"cancelled", "cancelled"})
	case "TENTATIVE":
		card.Badges = append(card.Badges, icalBadge{"tentative", "tentative"})
	case "COMPLETED":
		card.Badges = append(card.Badges, icalBadge{"completed", "done"})
	case "IN-PROCESS":
		card.Badges = append(card.Badges, icalBadge{"in progress", ""})
	case "NEEDS-ACTION":
		card.Badges = append(card.Badges, icalBadge{"needs action", "tentative"})
	}
	switch strings.ToUpper(c.text("CLASS")) {
	case "PRIVATE":
		card.Badges = append(card.Badges, icalBadge{"private", ""})
	case "CONFIDENTIAL":
		card.Badges = append(card.Badges, icalBadge{"confidential", ""})
	}

	var start, end *icalTime
	if t, ok := z.parseTime(c.prop("DTSTART")); ok {
		start = &t
	}
	endName := "DTEND"
	if c.Name == "VTODO" {
		endName = "DUE"
	}
	if t, ok := z.parseTime(c.prop(endName)); ok {
		end = &t
	} else if start != nil {
		if d, ok := parseICalDuration(c.text("DURATION")); ok && d > 0 {
			e := *start
			e.Time = e.Time.Add(d)
			end = &e
		}
	}
	if c.Name == "VTODO" && start == nil && end != nil {
		card.When = "due " + icalStamp(*end, z.local)
	} else {
		card.When, card.WhenNote = icalWhen(start, end, z.local)
	}
	first := start
	if first == nil {
		first = end
	}
	if first != nil {
		card.hasStart = true
		card.sortKey = first.sortKey(z.local)
		d, _ := first.display(z.local)
		card.Short = d.Format("Jan 2, 2006")
		if !first.DateOnly {
			card.Short += ", " + d.Format(icalClockFmt)
		}
	}

	if p := c.prop("RRULE"); p != nil {
		if desc, ok := describeRRule(p.Value, start, z.local); ok {
			card.Repeats = desc
		} else {
			card.Repeats = p.Value
		}
	}
	card.Exceptions = z.dateList(c.props("EXDATE"))
	card.Extra = z.dateList(c.props("RDATE"))

	if loc := c.text("LOCATION"); loc != "" {
		card.Location = linkifyICalText(loc)
	}
	if p := c.prop("ORGANIZER"); p != nil {
		o := icalPersonFrom(*p)
		card.Organizer = &o
	}
	for _, p := range c.props("ATTENDEE") {
		card.Attendees = append(card.Attendees, icalPersonFrom(p))
	}
	if d := c.text("DESCRIPTION"); d != "" {
		card.Description = linkifyICalText(d)
	}
	for _, name := range []string{"URL", "CONFERENCE", "ATTACH"} {
		for _, p := range c.props(name) {
			href := safeICalHref(strings.TrimSpace(p.Value))
			if href == "" {
				continue
			}
			text := p.param("LABEL")
			if text == "" {
				text = p.param("FILENAME")
			}
			if text == "" {
				text = href
			}
			card.Links = append(card.Links, icalLink{Text: text, Href: href})
		}
	}
	for _, child := range c.Children {
		if child.Name == "VALARM" {
			if s := z.describeAlarm(child); s != "" {
				card.Alarms = append(card.Alarms, s)
			}
		}
	}

	if p := c.prop("CATEGORIES"); p != nil {
		if list := icalTextList(p.Value); len(list) > 0 {
			card.Facts = append(card.Facts, icalFact{"Categories", strings.Join(list, ", ")})
		}
	}
	if p := c.prop("RECURRENCE-ID"); p != nil {
		if t, ok := z.parseTime(p); ok {
			card.Facts = append(card.Facts, icalFact{"Occurrence of", icalStamp(t, z.local)})
		}
	}
	if s := c.text("PERCENT-COMPLETE"); s != "" {
		card.Facts = append(card.Facts, icalFact{"Complete", s + "%"})
	}
	if n, err := strconv.Atoi(c.text("PRIORITY")); err == nil && n > 0 {
		level := "medium"
		switch {
		case n <= 4:
			level = "high"
		case n >= 6:
			level = "low"
		}
		card.Facts = append(card.Facts, icalFact{"Priority", fmt.Sprintf("%s (%d)", level, n)})
	}
	if s := c.text("SEQUENCE"); s != "" && s != "0" {
		card.Facts = append(card.Facts, icalFact{"Revision", s})
	}
	for _, name := range []string{"LAST-MODIFIED", "DTSTAMP"} {
		if t, ok := z.parseTime(c.prop(name)); ok {
			card.Facts = append(card.Facts, icalFact{"Updated", icalStamp(t, z.local)})
			break
		}
	}

	for _, p := range c.Props {
		card.Props = append(card.Props, z.propView(p))
	}
	return card
}

// dateList words EXDATE/RDATE values: "Sep 29, 2026, Oct 6, 2026", with a
// long list cut short.
func (z *icalZones) dateList(props []icalProp) string {
	var all []icalTime
	for _, p := range props {
		all = append(all, z.times(p)...)
	}
	const show = 8
	var out []string
	for i, t := range all {
		if i == show {
			out = append(out, fmt.Sprintf("and %d more", len(all)-show))
			break
		}
		d, _ := t.display(z.local)
		if t.DateOnly {
			out = append(out, d.Format("Jan 2, 2006"))
		} else {
			out = append(out, d.Format("Jan 2, 2006")+", "+d.Format(icalClockFmt))
		}
	}
	return strings.Join(out, "; ")
}

// describeAlarm words a VALARM: "15 minutes before start", "1 day before
// start (email)", "at Tue, Sep 22, 2026, 1:45 PM EDT".
func (z *icalZones) describeAlarm(a *icalComponent) string {
	trigger := a.prop("TRIGGER")
	if trigger == nil {
		return ""
	}
	var when string
	if d, ok := parseICalDuration(trigger.Value); ok {
		rel := "start"
		if strings.EqualFold(trigger.param("RELATED"), "END") {
			rel = "end"
		}
		switch {
		case d == 0:
			when = "at " + rel
		case d < 0:
			when = humanICalDuration(-d) + " before " + rel
		default:
			when = humanICalDuration(d) + " after " + rel
		}
	} else if t, ok := z.parseTime(trigger); ok {
		when = "at " + icalStamp(t, z.local)
	} else {
		when = strings.TrimSpace(trigger.Value)
	}
	switch strings.ToUpper(a.text("ACTION")) {
	case "EMAIL":
		when += " (email)"
	case "AUDIO":
		when += " (sound)"
	case "NONE":
		return ""
	}
	return when
}

// propView is a property as it appears in a card's table of everything:
// dates formatted, text unescaped, long values cut short.
func (z *icalZones) propView(p icalProp) icalPropView {
	var params []string
	for name, values := range p.Params {
		params = append(params, name+"="+strings.Join(values, ","))
	}
	sort.Strings(params)

	value := p.text()
	switch {
	case icalDateProps[p.Name]:
		var stamps []string
		for _, t := range z.times(p) {
			stamps = append(stamps, icalStamp(t, z.local))
		}
		if len(stamps) > 0 {
			value = strings.Join(stamps, "; ")
		}
	case p.Name == "DURATION":
		if d, ok := parseICalDuration(p.Value); ok {
			value = humanICalDuration(d)
		}
	}
	const maxLen = 500
	if len(value) > maxLen {
		n := maxLen
		for n > 0 && !utf8.RuneStart(value[n]) {
			n--
		}
		value = value[:n] + "…"
	}
	return icalPropView{Name: p.Name, Params: strings.Join(params, "; "), Value: value}
}

type icalSection struct {
	Title string
	Count int
	Cards []icalCard
}

type icalPage struct {
	Title    string
	Crumbs   []crumb
	RawHref  string
	Heading  string
	Badges   []icalBadge
	Facts    []icalFact
	Empty    bool
	Sections []icalSection
	Source   template.HTML
	Lines    int
}

// buildICalPage lays out a calendar: its own facts up top, then a section
// of cards per component kind, events first, each section in date order.
// It reports false when src holds no calendar at all.
func buildICalPage(src string, local *time.Location) (icalPage, bool) {
	root := parseICalendar(src)
	z := newICalZones(local)
	var page icalPage

	// First pass: calendar-level properties and time zones, so every card
	// can use them.
	var calendars, zones []*icalComponent
	var walk func(c *icalComponent)
	walk = func(c *icalComponent) {
		switch c.Name {
		case "VCALENDAR":
			calendars = append(calendars, c)
		case "VTIMEZONE":
			zones = append(zones, c)
		}
		for _, child := range c.Children {
			walk(child)
		}
	}
	walk(root)
	if len(calendars) == 0 {
		calendars = []*icalComponent{root}
	}
	cal := calendars[0]

	page.Heading = cal.text("X-WR-CALNAME")
	switch strings.ToUpper(cal.text("METHOD")) {
	case "REQUEST":
		page.Badges = append(page.Badges, icalBadge{"invitation", ""})
	case "CANCEL":
		page.Badges = append(page.Badges, icalBadge{"cancellation", "cancelled"})
	case "REPLY":
		page.Badges = append(page.Badges, icalBadge{"reply", ""})
	case "COUNTER":
		page.Badges = append(page.Badges, icalBadge{"counter-proposal", ""})
	case "DECLINECOUNTER":
		page.Badges = append(page.Badges, icalBadge{"counter-proposal declined", "cancelled"})
	case "ADD":
		page.Badges = append(page.Badges, icalBadge{"addition", ""})
	case "REFRESH":
		page.Badges = append(page.Badges, icalBadge{"refresh request", ""})
	}
	if d := cal.text("X-WR-CALDESC"); d != "" {
		page.Facts = append(page.Facts, icalFact{"Description", d})
	}
	if id := icalProducer(cal.text("PRODID")); id != "" {
		page.Facts = append(page.Facts, icalFact{"Produced by", id})
	}

	var tzids []string
	if tz := cal.text("X-WR-TIMEZONE"); tz != "" {
		z.floating = loadICalZone(tz)
		tzids = append(tzids, tz)
	}
	for _, vt := range zones {
		id := vt.text("TZID")
		if id == "" {
			continue
		}
		if !slices.Contains(tzids, id) {
			tzids = append(tzids, id)
		}
		if loc := vt.text("X-LIC-LOCATION"); loc != "" {
			z.alias[id] = loc
		}
	}
	if len(tzids) > 0 {
		page.Facts = append(page.Facts, icalFact{"Time zone" + plural(len(tzids)), strings.Join(tzids, ", ")})
	}

	// Second pass: a card per event-like component, wherever it sits.
	byKind := map[string][]icalCard{}
	var other []icalCard
	total := 0
	var collect func(c *icalComponent)
	collect = func(c *icalComponent) {
		for _, child := range c.Children {
			switch child.Name {
			case "VCALENDAR":
				collect(child)
				continue
			case "VTIMEZONE", "VALARM", "STANDARD", "DAYLIGHT", "":
				continue
			}
			card := z.card(child)
			total++
			known := false
			for _, k := range icalKinds {
				if k.name == child.Name {
					byKind[k.name] = append(byKind[k.name], card)
					known = true
				}
			}
			if !known {
				other = append(other, card)
			}
		}
	}
	collect(root)
	if total == 0 && len(calendars) == 1 && calendars[0] == root {
		return icalPage{}, false
	}

	addSection := func(title string, cards []icalCard) {
		if len(cards) == 0 {
			return
		}
		sort.SliceStable(cards, func(i, j int) bool {
			if cards[i].hasStart != cards[j].hasStart {
				return cards[i].hasStart
			}
			return cards[i].sortKey < cards[j].sortKey
		})
		for i := range cards {
			cards[i].Open = total <= 10
		}
		page.Sections = append(page.Sections, icalSection{Title: title, Count: len(cards), Cards: cards})
	}
	for _, k := range icalKinds {
		addSection(k.title, byKind[k.name])
	}
	addSection("Other components", other)
	page.Empty = total == 0
	return page, true
}

// icalProducer tidies a PRODID — "-//Google Inc//Google Calendar 70.9054//EN"
// — into "Google Inc · Google Calendar 70.9054".
func icalProducer(id string) string {
	var parts []string
	for _, part := range strings.Split(id, "//") {
		part = strings.TrimSpace(part)
		if part == "" || part == "-" {
			continue
		}
		parts = append(parts, part)
	}
	if n := len(parts); n > 1 && len(parts[n-1]) == 2 && strings.ToUpper(parts[n-1]) == parts[n-1] {
		parts = parts[:n-1] // a trailing language tag
	}
	return strings.Join(parts, " · ")
}

func (s fileServer) serveICalendar(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		// text/calendar would download; too big to lay out, it at least
		// displays as text.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.serveRaw(w, r, name, info)
		return
	}

	data, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}
	src := string(data)

	base := path.Base(name)
	page, ok := buildICalPage(src, time.Local)
	if !ok {
		// Not a calendar at all: show it as written, with line numbers.
		s.renderSourcePage(w, r, name, info, path.Base(viewName(name))+".txt", src)
		return
	}
	page.Title = base
	page.Crumbs = s.breadcrumbs(path.Dir(name))
	page.RawHref = (&url.URL{Path: base, RawQuery: "raw=1"}).String()
	if page.Heading == "" {
		page.Heading = base
	}
	if code, err := highlightSource(base+".txt", src); err == nil {
		page.Source = code
		page.Lines = len(strings.Split(strings.TrimRight(src, "\r\n"), "\n"))
	}

	var buf bytes.Buffer
	if err := icalTemplate.Execute(&buf, page); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "cannot render calendar", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, strings.TrimSuffix(base, path.Ext(base))+".html", info.ModTime(), bytes.NewReader(buf.Bytes()))
}

var icalTemplate = template.Must(template.New("ical").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0 auto;
    max-width: 70em;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  h1 { margin: 0 0 0.5rem; font-size: 1.4rem; font-weight: 600; overflow-wrap: anywhere; }
  h2 { margin: 1.75rem 0 0.5rem; font-size: 1rem; font-weight: 600; }
  span.count { margin-left: 0.4rem; color: #57606a; font-weight: 400; }
  .badge {
    display: inline-block;
    margin-left: 0.5rem;
    padding: 0.1rem 0.55rem;
    border-radius: 1em;
    font-size: 0.72rem;
    font-weight: 600;
    vertical-align: middle;
    white-space: nowrap;
    background: #ddf4ff;
    color: #0550ae;
  }
  .badge.cancelled { background: #ffebe9; color: #a40e26; }
  .badge.tentative { background: #fff8c5; color: #7d4e00; }
  .badge.done { background: #dafbe1; color: #116329; }
  table.kv { border-collapse: collapse; font-size: 0.9rem; }
  table.kv td { padding: 0.3rem 1.25rem 0.3rem 0; vertical-align: top; }
  table.kv td.k { color: #57606a; white-space: nowrap; }
  .dim { color: #57606a; }
  p.dim { font-size: 0.9rem; }
  details.card { border: 1px solid #d0d7de; border-radius: 6px; margin: 0.6rem 0; background: #fff; }
  details.card > summary {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.5rem;
    padding: 0.6rem 1rem;
    cursor: pointer;
    font-weight: 600;
    list-style: none;
  }
  details.card > summary::-webkit-details-marker { display: none; }
  details.card > summary .badge { margin-left: 0; }
  details.card > summary .short { margin-left: auto; color: #57606a; font-weight: 400; font-size: 0.85rem; white-space: nowrap; }
  details.card > div { padding: 0.25rem 1rem 0.9rem; }
  .desc { white-space: pre-wrap; overflow-wrap: anywhere; }
  table.people { border-collapse: collapse; font-size: 0.9rem; }
  table.people td { padding: 0.1rem 0.9rem 0.1rem 0; vertical-align: baseline; }
  table.people td.mark { width: 1em; padding-right: 0.5rem; text-align: center; }
  .accepted { color: #1a7f37; }
  .declined { color: #cf222e; }
  .tentative { color: #9a6700; }
  .needs { color: #8c959f; }
  details.props { margin-top: 0.75rem; }
  details.props > summary, details.src > summary { color: #57606a; font-size: 0.85rem; cursor: pointer; }
  div.props { overflow-x: auto; }
  table.props {
    border-collapse: collapse;
    margin-top: 0.4rem;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.8rem;
    line-height: 1.45;
  }
  table.props td { padding: 0.1rem 1rem 0.1rem 0; vertical-align: top; }
  table.props td.n { color: #57606a; white-space: nowrap; }
  table.props td.p { color: #8c959f; white-space: nowrap; }
  table.props td.v { white-space: pre-wrap; overflow-wrap: anywhere; }
  details.src { margin-top: 1.75rem; }
  div.source {
    margin-top: 0.5rem;
    border: 1px solid #d0d7de;
    border-radius: 6px;
    overflow-x: auto;
    background-color: #fff;
  }
  div.source pre {
    margin: 0;
    padding: 0.75rem 0;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    line-height: 1.45;
  }
` + lineAnchorCSS + `</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a></nav>
<h1>{{.Heading}}{{range .Badges}}<span class="badge{{with .Class}} {{.}}{{end}}">{{.Text}}</span>{{end}}</h1>
{{if .Facts}}<table class="kv">
{{range .Facts}}<tr><td class="k">{{.Key}}</td><td>{{.Value}}</td></tr>
{{end}}</table>
{{end}}{{if .Empty}}<p class="dim">No events.</p>
{{end}}{{range .Sections}}<h2>{{.Title}}<span class="count">{{.Count}}</span></h2>
{{range .Cards}}<details class="card"{{if .Open}} open{{end}}>
<summary><span class="t">{{.Title}}</span>{{range .Badges}}<span class="badge{{with .Class}} {{.}}{{end}}">{{.Text}}</span>{{end}}{{if .Short}}<span class="short">{{.Short}}</span>{{end}}</summary>
<div>
<table class="kv">
{{if .When}}<tr><td class="k">When</td><td>{{.When}}{{if .WhenNote}}<br><span class="dim">{{.WhenNote}}</span>{{end}}</td></tr>
{{end}}{{if .Repeats}}<tr><td class="k">Repeats</td><td>{{.Repeats}}</td></tr>
{{end}}{{if .Exceptions}}<tr><td class="k">Except</td><td>{{.Exceptions}}</td></tr>
{{end}}{{if .Extra}}<tr><td class="k">Also on</td><td>{{.Extra}}</td></tr>
{{end}}{{if .Location}}<tr><td class="k">Where</td><td>{{.Location}}</td></tr>
{{end}}{{if .Organizer}}<tr><td class="k">Organizer</td><td>{{with .Organizer}}{{if .Href}}<a href="{{.Href}}">{{.Name}}</a>{{else}}{{.Name}}{{end}}{{if .Email}} <span class="dim">{{.Email}}</span>{{end}}{{end}}</td></tr>
{{end}}{{if .Attendees}}<tr><td class="k">Attendees</td><td><table class="people">
{{range .Attendees}}<tr><td class="mark{{with .Class}} {{.}}{{end}}">{{.Mark}}</td><td>{{if .Href}}<a href="{{.Href}}">{{.Name}}</a>{{else}}{{.Name}}{{end}}</td><td class="dim">{{.Email}}</td><td class="dim">{{.Role}}</td><td{{with .Class}} class="{{.}}"{{end}}>{{.Status}}</td></tr>
{{end}}</table></td></tr>
{{end}}{{if .Description}}<tr><td class="k">Description</td><td><div class="desc">{{.Description}}</div></td></tr>
{{end}}{{if .Links}}<tr><td class="k">Links</td><td>{{range .Links}}<div><a href="{{.Href}}" target="_blank" rel="noopener">{{.Text}}</a></div>{{end}}</td></tr>
{{end}}{{if .Alarms}}<tr><td class="k">Reminders</td><td>{{range .Alarms}}<div>{{.}}</div>{{end}}</td></tr>
{{end}}{{range .Facts}}<tr><td class="k">{{.Key}}</td><td>{{.Value}}</td></tr>
{{end}}</table>
<details class="props"><summary>All properties<span class="count">{{len .Props}}</span></summary>
<div class="props"><table class="props">
{{range .Props}}<tr><td class="n">{{.Name}}</td><td class="p">{{.Params}}</td><td class="v">{{.Value}}</td></tr>
{{end}}</table></div></details>
</div>
</details>
{{end}}{{end}}{{if .Source}}<details class="src"><summary>Source<span class="count">{{.Lines}} lines</span></summary>
<div class="source">
{{.Source}}
</div></details>
` + lineAnchorJS + `{{end}}` + pageFooter + `</body>
</html>
`))

// tableDelims maps delimited-text extensions rendered as HTML tables to
// their field separator.
var tableDelims = map[string]rune{
	".csv": ',',
	".tsv": '\t',
}

// maxTableRows caps how many data rows a table view shows; the remainder is
// summarized as a count.
const maxTableRows = 2000

func (s fileServer) serveTable(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxHighlightBytes {
		s.serveRaw(w, r, name, info)
		return
	}

	src, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	reader := csv.NewReader(bytes.NewReader(src))
	reader.Comma = tableDelims[strings.ToLower(path.Ext(viewName(name)))]
	reader.FieldsPerRecord = -1 // tolerate ragged rows
	reader.LazyQuotes = true

	records, err := reader.ReadAll()
	if err != nil || len(records) == 0 {
		if err != nil {
			log.Printf("parse %s: %v", name, err)
		}
		s.serveRaw(w, r, name, info)
		return
	}

	header, rows := records[0], records[1:]
	summary := fmt.Sprintf("%d rows × %d columns", len(rows), len(header))
	s.serveParsedTable(w, r, name, info, header, rows, summary)
}

// serveParsedTable is the shared tail of every single-file table view
// (csv/tsv, parquet): the query box, full-cell views, and the rendered
// table page, all over already-parsed rows.
func (s fileServer) serveParsedTable(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, header []string, rows [][]string, summary string) {
	if query := strings.TrimSpace(r.URL.Query().Get("q")); query != "" {
		s.serveTableQuery(w, r, name, info, query, func(ctx context.Context) (*sql.DB, error) {
			db, _, err := loadMemoryDB(ctx, []memTable{{name: "t", header: header, rows: rows}})
			return db, err
		})
		return
	}

	if ref := r.URL.Query().Get("cell"); ref != "" {
		row, col, ok := parseCellCoord(ref)
		if !ok || row > len(rows) {
			http.NotFound(w, r)
			return
		}
		s.renderCellView(w, r, info, s.breadcrumbs(path.Dir(name)), path.Base(name),
			header, rows[row-1], row, col, (&url.URL{Path: path.Base(name)}).String())
		return
	}

	page := s.tablePageFor(name)
	page.QueryForm = true
	page.Summary = summary
	page.Sheets = []sheetView{makeSheet("", header, displayCells(rows), cellSelfHref)}
	s.renderTablePage(w, r, name, info, page)
}

// Parquet files render and query exactly like csv: decoded to strings once
// (they are small under the cap) and passed through the shared table page
// and in-memory sqlite query machinery as a table named t.

const (
	// maxParquetBytes caps how large a parquet file is decoded.
	maxParquetBytes = 20 << 20

	// maxParquetRows caps how many rows are decoded — display shows 2000
	// anyway, and the cap bounds what a query loads; the summary line says
	// when it bites.
	maxParquetRows = 100_000
)

// maxParquetCellBytes bounds the decoded cell text held in memory. The
// input cap is on compressed bytes, and parquet's encodings can expand
// 20 MB of storage into gigabytes of strings; decoding stops (and the
// file falls back to a raw download) past this ceiling. A var so tests
// can shrink it.
var maxParquetCellBytes = int64(256 << 20)

func (s fileServer) serveParquet(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if info.Size() > maxParquetBytes {
		s.serveRaw(w, r, name, info)
		return
	}
	// Queries intercept before the display decode: the staging cache means
	// a run of queries decodes and stages once per file version.
	if query := strings.TrimSpace(r.URL.Query().Get("q")); query != "" {
		s.serveTableQuery(w, r, name, info, query, s.parquetQueryDB(name, info))
		return
	}
	release, ok := acquireHeavy(r.Context())
	if !ok {
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return
	}
	src, readErr := fs.ReadFile(s.fsys, name)
	var header []string
	var rows [][]string
	var total int64
	var parseErr error
	if readErr == nil {
		header, rows, total, parseErr = parquetRows(src)
	}
	release()
	if readErr != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}
	if parseErr != nil {
		log.Printf("parse parquet %s: %v", name, parseErr)
		s.serveRaw(w, r, name, info)
		return
	}
	summary := fmt.Sprintf("%d rows × %d columns", len(rows), len(header))
	if int64(len(rows)) < total {
		summary = fmt.Sprintf("first %d of %d rows × %d columns", len(rows), total, len(header))
	}
	s.serveParsedTable(w, r, name, info, header, rows, summary)
}

// parquetQueryDB returns the staging-database builder for a parquet file's
// query box: decode, then load as a table named t. It runs on a
// cachedMemoryDB miss, once per file version.
func (s fileServer) parquetQueryDB(name string, info fs.FileInfo) func(context.Context) (*sql.DB, error) {
	return func(ctx context.Context) (*sql.DB, error) {
		release, ok := acquireHeavy(ctx)
		if !ok {
			return nil, fmt.Errorf("server busy: %w", ctx.Err())
		}
		src, err := fs.ReadFile(s.fsys, name)
		var header []string
		var rows [][]string
		if err == nil {
			header, rows, _, err = parquetRows(src)
		}
		release()
		if err != nil {
			return nil, err
		}
		db, _, err := loadMemoryDB(ctx, []memTable{{name: "t", header: header, rows: rows}})
		return db, err
	}
}

// parquetRows decodes a parquet file into a header and string rows,
// reading at most maxParquetRows. Column order follows the schema; NULL
// values become empty strings. The decoder panics on some malformed
// inputs, so the recover turns those into ordinary errors and the file
// falls back to a raw download.
func parquetRows(data []byte) (header []string, rows [][]string, total int64, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("parquet decode: %v", p)
		}
	}()

	pf, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, 0, err
	}
	// The generic map reader cannot derive a schema from its type
	// parameter; the file's own schema supplies it.
	reader := parquet.NewGenericReader[map[string]any](bytes.NewReader(data), pf.Schema())
	defer reader.Close()
	total = reader.NumRows()
	for _, f := range reader.Schema().Fields() {
		header = append(header, f.Name())
	}

	buf := make([]map[string]any, 256)
	var cellBytes int64
	for len(rows) < maxParquetRows {
		for i := range buf {
			buf[i] = make(map[string]any, len(header))
		}
		n, readErr := reader.Read(buf)
		for _, rec := range buf[:n] {
			row := make([]string, len(header))
			for i, col := range header {
				if v, ok := rec[col]; ok && v != nil {
					row[i] = parquetCellString(v)
					cellBytes += int64(len(row[i]))
				}
			}
			if cellBytes > maxParquetCellBytes {
				return nil, nil, 0, fmt.Errorf("parquet decodes to over %d bytes of text", int64(maxParquetCellBytes))
			}
			rows = append(rows, row)
			if len(rows) == maxParquetRows {
				break
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, nil, 0, readErr
		}
		if n == 0 {
			break
		}
	}
	return header, rows, total, nil
}

// parquetCellString formats one decoded parquet value for display and
// querying: byte arrays as text, everything else via fmt.
func parquetCellString(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return fmt.Sprint(v)
}

// serveTableQuery answers the query box on a tabular file: build stages the
// data into an in-memory sqlite database (cached per file version, so a run
// of queries doesn't restage every request), and the query runs through the
// same screening, rendering, and cell-view machinery as sqlite databases.
func (s fileServer) serveTableQuery(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, query string, build func(context.Context) (*sql.DB, error)) {
	page := s.tablePageFor(name)
	page.QueryForm = true
	page.Query = query

	if !readOnlySQL(query) {
		page.QueryError = readOnlyQueryMessage
		s.renderTablePage(w, r, name, info, page)
		return
	}

	db, cleanup, err := cachedMemoryDB(r.Context(), s.memDBKey(name, info), build)
	if err != nil {
		page.QueryError = err.Error()
		s.renderTablePage(w, r, name, info, page)
		return
	}
	defer cleanup()

	if ref := r.URL.Query().Get("cell"); ref != "" {
		row, col, ok := parseCellCoord(ref)
		if !ok {
			http.NotFound(w, r)
			return
		}
		hdr, cells, err := sqliteQueryRow(r.Context(), db, query, row)
		if err != nil || cells == nil {
			http.NotFound(w, r)
			return
		}
		s.renderCellView(w, r, info, s.breadcrumbs(path.Dir(name)), path.Base(name),
			hdr, cells, row, col, (&url.URL{Path: path.Base(name), RawQuery: "q=" + url.QueryEscape(query)}).String())
		return
	}

	sheet, err := sqliteQuerySheet(r.Context(), db, query, func(row, col int) string {
		return fmt.Sprintf("?q=%s&cell=%d,%d", url.QueryEscape(query), row, col)
	})
	if err != nil {
		page.QueryError = err.Error()
	} else {
		page.Sheets = []sheetView{sheet}
	}
	s.renderTablePage(w, r, name, info, page)
}

func (s fileServer) tablePageFor(name string) tablePage {
	return tablePage{
		Title:   path.Base(name),
		Crumbs:  s.breadcrumbs(path.Dir(name)),
		RawHref: (&url.URL{Path: path.Base(name), RawQuery: "raw=1"}).String(),
	}
}

func (s fileServer) renderTablePage(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, page tablePage) {
	var buf bytes.Buffer
	if err := tableTemplate.Execute(&buf, page); err != nil {
		log.Printf("render table %s: %v", name, err)
		http.Error(w, "cannot render table", http.StatusInternalServerError)
		return
	}

	outName := strings.TrimSuffix(path.Base(name), path.Ext(name)) + ".html"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, outName, info.ModTime(), bytes.NewReader(buf.Bytes()))
}

// makeSheet builds one displayed table, capping rows at maxTableRows.
// Column numbers span the widest displayed row so coordinates stay
// meaningful even when rows are ragged. cellHref returns the href of the
// full-text view for a Cut cell's 1-based display coordinates; without one,
// Cut cells fall back to a plain ellipsis.
func makeSheet(name string, header []string, rows [][]tableCell, cellHref func(row, col int) string) sheetView {
	sheet := sheetView{Name: name, Header: header}

	if len(rows) > maxTableRows {
		sheet.Omitted = len(rows) - maxTableRows
		rows = rows[:maxTableRows]
	}

	maxCols := len(header)
	for _, cells := range rows {
		if len(cells) > maxCols {
			maxCols = len(cells)
		}
	}
	sheet.ColNums = make([]int, maxCols)
	for i := range sheet.ColNums {
		sheet.ColNums[i] = i + 1
	}

	sheet.Rows = make([]tableRow, len(rows))
	for i, cells := range rows {
		for j := range cells {
			if !cells[j].Cut {
				continue
			}
			if cellHref != nil {
				cells[j].More = cellHref(i+1, j+1)
			} else {
				cells[j].Text += "…"
			}
		}
		sheet.Rows[i] = tableRow{N: i + 1, Cells: cells}
	}
	return sheet
}

// cellSelfHref addresses a cell's full-text view on the current page URL.
func cellSelfHref(row, col int) string {
	return fmt.Sprintf("?cell=%d,%d", row, col)
}

// parseCellCoord parses a 1-based "row,col" reference from a table view's
// ?cell= parameter, bounded by the rows a table view can display.
func parseCellCoord(ref string) (row, col int, ok bool) {
	rs, cs, found := strings.Cut(ref, ",")
	if !found {
		return 0, 0, false
	}
	row, rErr := strconv.Atoi(rs)
	col, cErr := strconv.Atoi(cs)
	if rErr != nil || cErr != nil || row < 1 || col < 1 || row > maxTableRows {
		return 0, 0, false
	}
	return row, col, true
}

type tablePage struct {
	Title      string
	Crumbs     []crumb
	RawHref    string
	Summary    string
	QueryForm  bool
	Query      string
	QueryError string
	Sheets     []sheetView
	Schema     template.HTML
}

type sheetView struct {
	Name    string
	Summary string
	Header  []string
	ColNums []int
	Rows    []tableRow
	Omitted int
}

type tableRow struct {
	N     int
	Cells []tableCell
}

// tableCell is one displayed table cell. Cut marks text cut short at
// maxCellChars whose full content is plain text; makeSheet turns Cut cells
// into "… more" links by filling More with the full-text view's href. Link
// is the external URL the cell's full text names, when it names one.
type tableCell struct {
	Text string
	Cut  bool
	More string
	Link string
}

// Tabular containers — xlsx workbooks and sqlite databases — browse like
// directories: navigating to the file lists its sheets or tables, and each
// member renders as a single CSV-style table page. Non-navigation fetches of
// a member (and ?raw=1) export it as CSV.

const (
	// maxXLSXBytes caps how large a workbook is parsed.
	maxXLSXBytes = 10 << 20
)

// maxXLSXQueryCells bounds how many cells the query box stages across
// all of a workbook's sheets: a 10 MB zip can expand far beyond what a
// table view would ever display. A var so tests can shrink it.
var maxXLSXQueryCells = 1_000_000

const (
	// maxSQLiteBytes caps how large a database is copied out for viewing;
	// the copy is needed because the sqlite driver wants a real file path,
	// which also lets databases inside archives work.
	maxSQLiteBytes = 100 << 20
)

// containerMember is one sheet or table inside a tabular container.
type containerMember struct {
	Name   string
	Detail string // listing metadata: "N rows × M columns", or "view" etc.
	Bytes  string // on-disk footprint (sqlite with dbstat only)
}

func (s fileServer) serveContainerListing(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	if !strings.HasSuffix(r.URL.Path, "/") {
		u := *r.URL
		u.Path += "/"
		http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
		return
	}

	page := directoryPage{
		Title:   "/" + s.displayPath(name),
		Crumbs:  s.breadcrumbs(name),
		RawHref: (&url.URL{Path: s.base + "/" + name, RawQuery: "raw=1"}).String(),
		Entries: []dirEntryView{{Name: "..", Href: "../", IsDir: true}},
	}

	var members []containerMember
	var err error
	if isXLSX(name) {
		members, page.Summary, page.QueryHint, err = s.xlsxMembers(name, info)
		if err == nil {
			page.QueryForm = true
			page.Query = strings.TrimSpace(r.URL.Query().Get("q"))
			if page.Query != "" {
				if !readOnlySQL(page.Query) {
					page.QueryError = readOnlyQueryMessage
				} else if db, cleanup, qErr := cachedMemoryDB(r.Context(), s.memDBKey(name, info), func(ctx context.Context) (*sql.DB, error) {
					db, _, err := s.xlsxMemoryDB(ctx, name, info)
					return db, err
				}); qErr != nil {
					page.QueryError = qErr.Error()
				} else {
					defer cleanup()
					if ref := r.URL.Query().Get("cell"); ref != "" {
						s.serveQueryCell(w, r, db, name, info, page.Query, ref)
						return
					}
					query := page.Query
					sheet, qErr := sqliteQuerySheet(r.Context(), db, query, func(row, col int) string {
						return fmt.Sprintf("?q=%s&cell=%d,%d", url.QueryEscape(query), row, col)
					})
					if qErr != nil {
						page.QueryError = qErr.Error()
					} else {
						page.QuerySheet = &sheet
					}
				}
			}
		}
	} else {
		db, cleanup, dbErr := s.openSQLite(r.Context(), name, info)
		if dbErr == nil {
			defer cleanup()
			// On-disk databases can be huge: serve the listing instantly
			// with names only and let statsJS fill in per-table stats with
			// a progress indicator. Archive-backed ones are small; compute
			// synchronously.
			page.StatsAsync = s.dir != ""
			members, page.Summary, err = sqliteMemberList(r.Context(), db, !page.StatsAsync)

			page.QueryForm = true
			if len(members) > 0 {
				page.QueryHint = queryHintName(members[0].Name)
			}
			page.Query = strings.TrimSpace(r.URL.Query().Get("q"))
			if page.Query != "" {
				if !readOnlySQL(page.Query) {
					page.QueryError = readOnlyQueryMessage
				} else if ref := r.URL.Query().Get("cell"); ref != "" {
					s.serveQueryCell(w, r, db, name, info, page.Query, ref)
					return
				} else {
					query := page.Query
					sheet, qErr := sqliteQuerySheet(r.Context(), db, query, func(row, col int) string {
						return fmt.Sprintf("?q=%s&cell=%d,%d", url.QueryEscape(query), row, col)
					})
					if qErr != nil {
						page.QueryError = qErr.Error()
					} else {
						page.QuerySheet = &sheet
					}
				}
			}
		} else {
			err = dbErr
		}
	}
	if err != nil {
		log.Printf("open container %s: %v", name, err)
		s.serveRaw(w, r, name, info)
		return
	}

	for _, m := range members {
		page.Entries = append(page.Entries, dirEntryView{
			Name:    m.Name,
			Href:    (&url.URL{Path: m.Name}).String(),
			Size:    m.Detail,
			ModTime: m.Bytes,
		})
	}

	var buf bytes.Buffer
	if err := directoryTemplate.Execute(&buf, page); err != nil {
		log.Printf("render container %s: %v", name, err)
		http.Error(w, "cannot render listing", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(buf.Bytes()))
}

// sqliteQuerySheet runs one read-only query and shapes the result as a
// displayable sheet, reading at most maxTableRows rows.
func sqliteQuerySheet(ctx context.Context, db *sql.DB, query string, cellHref func(row, col int) string) (sheetView, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return sheetView{}, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return sheetView{}, err
	}

	var body [][]tableCell
	truncated := false
	for rows.Next() {
		if len(body) == maxTableRows {
			truncated = true
			break
		}
		cells, err := scanSQLiteRow(rows, len(cols), formatSQLiteValue)
		if err != nil {
			return sheetView{}, err
		}
		body = append(body, cells)
	}
	if err := rows.Err(); err != nil {
		return sheetView{}, err
	}

	sheet := makeSheet("", cols, body, cellHref)
	sheet.Summary = fmt.Sprintf("%d row%s × %d column%s", len(body), plural(len(body)), len(cols), plural(len(cols)))
	if truncated {
		sheet.Summary = fmt.Sprintf("first %d rows × %d column%s", maxTableRows, len(cols), plural(len(cols)))
	}
	return sheet, nil
}

// serveQueryCell serves the full-text view of one cell of a query result,
// addressed by the 1-based display coordinates of the result sheet.
func (s fileServer) serveQueryCell(w http.ResponseWriter, r *http.Request, db *sql.DB, name string, info fs.FileInfo, query, ref string) {
	row, col, ok := parseCellCoord(ref)
	if !ok {
		http.NotFound(w, r)
		return
	}
	header, cells, err := sqliteQueryRow(r.Context(), db, query, row)
	if err != nil {
		log.Printf("query cell of %s: %v", name, err)
		http.NotFound(w, r)
		return
	}
	if cells == nil {
		http.NotFound(w, r)
		return
	}
	s.renderCellView(w, r, info, s.breadcrumbs(name), "query",
		header, cells, row, col, (&url.URL{RawQuery: "q=" + url.QueryEscape(query)}).String())
}

// sqliteQueryRow re-runs a query and returns the full text of its row'th
// result row (1-based); a nil row means the result has fewer rows.
func sqliteQueryRow(ctx context.Context, db *sql.DB, query string, row int) (header, cells []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	header, err = rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	for i := 0; i < row; i++ {
		if !rows.Next() {
			return header, nil, rows.Err()
		}
	}
	cells, err = scanSQLiteRow(rows, len(header), csvSQLiteValue)
	return header, cells, err
}

// serveContainerMember serves one sheet or table: a table page for browser
// navigations, CSV bytes otherwise.
func (s fileServer) serveContainerMember(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, member string) {
	if r.URL.Query().Get("raw") != "1" && wantsDocument(r.Header) {
		if ref := r.URL.Query().Get("cell"); ref != "" {
			s.serveMemberCell(w, r, name, info, member, ref)
			return
		}
		s.serveMemberTable(w, r, name, info, member)
		return
	}
	s.serveMemberCSV(w, r, name, info, member)
}

func (s fileServer) serveMemberTable(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, member string) {
	var (
		header []string
		body   [][]tableCell
		total  int64
		schema string
		err    error
	)
	if isXLSX(name) {
		var rows [][]string
		header, rows, total, err = s.xlsxMemberRows(name, info, member)
		body = displayCells(rows)
	} else {
		header, body, total, schema, err = s.sqliteMemberData(r.Context(), name, info, member, maxTableRows)
	}
	if err != nil {
		log.Printf("member %s of %s: %v", member, name, err)
		http.NotFound(w, r)
		return
	}

	sheet := makeSheet("", header, body, cellSelfHref)
	if omitted := int(total) - len(sheet.Rows); omitted > 0 {
		sheet.Omitted = omitted
	}
	cols := len(sheet.ColNums)

	page := tablePage{
		Title:   member,
		Crumbs:  s.breadcrumbs(name),
		RawHref: (&url.URL{Path: member, RawQuery: "raw=1"}).String(),
		Summary: fmt.Sprintf("%d row%s × %d column%s", total, plural(int(total)), cols, plural(cols)),
		Sheets:  []sheetView{sheet},
	}
	if schema != "" {
		page.Schema = highlightSchema(schema)
	}
	s.renderTablePage(w, r, name, info, page)
}

func (s fileServer) xlsxMemberRows(name string, info fs.FileInfo, member string) (header []string, body [][]string, total int64, err error) {
	wb, err := s.openXLSX(name, info)
	if err != nil {
		return nil, nil, 0, err
	}
	defer wb.Close()

	rows, err := wb.GetRows(member)
	if err != nil {
		return nil, nil, 0, err
	}
	rows = dropLeadingEmptyRows(rows)
	if len(rows) > 0 {
		header, body = rows[0], rows[1:]
	}
	return header, body, int64(len(body)), nil
}

// serveMemberCell serves the full-text view of one cell of a sheet or table,
// addressed by the 1-based display coordinates of the member table view.
func (s fileServer) serveMemberCell(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, member, ref string) {
	row, col, ok := parseCellCoord(ref)
	if !ok {
		http.NotFound(w, r)
		return
	}

	var header, cells []string
	var err error
	if isXLSX(name) {
		var body [][]string
		header, body, _, err = s.xlsxMemberRows(name, info, member)
		if err == nil && row <= len(body) {
			cells = body[row-1]
		}
	} else {
		header, cells, err = s.sqliteMemberRow(r.Context(), name, info, member, row)
	}
	if err != nil {
		log.Printf("cell %s of %s: %v", member, name, err)
		http.NotFound(w, r)
		return
	}
	if cells == nil {
		http.NotFound(w, r)
		return
	}
	s.renderCellView(w, r, info, s.breadcrumbs(name), member,
		header, cells, row, col, (&url.URL{Path: member}).String())
}

// sqliteMemberRow fetches one row of a table, full text, by its 1-based
// position in the member table view. A nil row means the table is shorter.
func (s fileServer) sqliteMemberRow(ctx context.Context, name string, info fs.FileInfo, member string, row int) (header, cells []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	db, cleanup, err := s.openSQLite(ctx, name, info)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %s LIMIT 1 OFFSET %d", quoteSQLiteIdent(member), row-1))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	header, err = rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	if !rows.Next() {
		return header, nil, rows.Err()
	}
	cells, err = scanSQLiteRow(rows, len(header), csvSQLiteValue)
	return header, cells, err
}

// sqliteMemberData fetches one table's display rows, total count, and its
// schema (the CREATE statements for the table and everything attached to it).
func (s fileServer) sqliteMemberData(ctx context.Context, name string, info fs.FileInfo, member string, limit int) (header []string, body [][]tableCell, total int64, schema string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	db, cleanup, err := s.openSQLite(ctx, name, info)
	if err != nil {
		return nil, nil, 0, "", err
	}
	defer cleanup()

	quoted := quoteSQLiteIdent(member)
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoted).Scan(&total); err != nil {
		return nil, nil, 0, "", err
	}

	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %s LIMIT %d", quoted, limit))
	if err != nil {
		return nil, nil, 0, "", err
	}
	defer rows.Close()

	header, err = rows.Columns()
	if err != nil {
		return nil, nil, 0, "", err
	}
	body, err = scanSQLiteRows(rows, len(header), formatSQLiteValue)
	if err != nil {
		return nil, nil, 0, "", err
	}

	schemaRows, err := db.QueryContext(ctx,
		"SELECT sql FROM sqlite_master WHERE tbl_name = ? AND sql IS NOT NULL ORDER BY rowid", member)
	if err != nil {
		return nil, nil, 0, "", err
	}
	defer schemaRows.Close()

	var stmts []string
	for schemaRows.Next() {
		var stmt string
		if err := schemaRows.Scan(&stmt); err != nil {
			return nil, nil, 0, "", err
		}
		stmts = append(stmts, prettySQL(stmt)+";")
	}
	schema = strings.Join(stmts, "\n\n")
	return header, body, total, schema, schemaRows.Err()
}

// prettySQL reformats a one-line CREATE TABLE statement so each column and
// constraint sits on its own line. Statements that are already multi-line
// (someone formatted them deliberately) and other statement kinds pass
// through untouched.
func prettySQL(stmt string) string {
	upper := strings.ToUpper(strings.TrimSpace(stmt))
	if strings.Contains(stmt, "\n") ||
		(!strings.HasPrefix(upper, "CREATE TABLE") && !strings.HasPrefix(upper, "CREATE VIRTUAL TABLE")) {
		return stmt
	}

	open, end, items := splitColumnList(stmt)
	if open < 0 || len(items) < 2 {
		return stmt
	}

	var b strings.Builder
	b.WriteString(strings.TrimSpace(stmt[:open]))
	b.WriteString(" (\n")
	for i, item := range items {
		b.WriteString("  ")
		b.WriteString(strings.TrimSpace(item))
		if i < len(items)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString(")")
	if tail := strings.TrimSpace(stmt[end+1:]); tail != "" {
		b.WriteString(" " + tail)
	}
	return b.String()
}

// splitColumnList locates the outermost parenthesized list in stmt and
// splits it on top-level commas, respecting nested parentheses, SQL string
// literals with doubled-quote escapes, and quoted identifiers (double
// quotes, backticks, brackets).
func splitColumnList(stmt string) (open, end int, items []string) {
	open, end = -1, -1
	depth := 0
	start := 0
	var quote byte
	for i := 0; i < len(stmt); i++ {
		c := stmt[i]
		if quote != 0 {
			switch {
			case quote == '[' && c == ']':
				quote = 0
			case c == quote:
				if i+1 < len(stmt) && stmt[i+1] == quote {
					i++ // doubled quote: escape, still inside
				} else {
					quote = 0
				}
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '[':
			quote = '['
		case '(':
			depth++
			if depth == 1 && open < 0 {
				open = i
				start = i + 1
			}
		case ')':
			depth--
			if depth == 0 && open >= 0 && end < 0 {
				end = i
				items = append(items, stmt[start:i])
			}
		case ',':
			if depth == 1 && end < 0 {
				items = append(items, stmt[start:i])
				start = i + 1
			}
		}
	}
	if end < 0 {
		return -1, -1, nil
	}
	return open, end, items
}

// highlightSchema renders SQL schema text with chroma, without line numbers.
func highlightSchema(schema string) template.HTML {
	escaped := template.HTML("<pre>" + template.HTMLEscapeString(schema) + "</pre>")

	lexer := lexers.Get("sql")
	if lexer == nil {
		return escaped
	}
	iterator, err := chroma.Coalesce(lexer).Tokenise(nil, schema)
	if err != nil {
		return escaped
	}
	var buf bytes.Buffer
	if err := chromahtml.New().Format(&buf, codeStyle, iterator); err != nil {
		return escaped
	}
	return template.HTML(buf.String())
}

func (s fileServer) serveMemberCSV(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo, member string) {
	if isXLSX(name) {
		wb, err := s.openXLSX(name, info)
		if err != nil {
			log.Printf("open xlsx %s: %v", name, err)
			http.NotFound(w, r)
			return
		}
		defer wb.Close()

		rows, err := wb.GetRows(member)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		writeCSV(w, r, member, func(cw *csv.Writer) error {
			for _, row := range dropLeadingEmptyRows(rows) {
				if err := cw.Write(row); err != nil {
					return err
				}
			}
			return nil
		})
		return
	}

	db, cleanup, err := s.openSQLite(r.Context(), name, info)
	if err != nil {
		log.Printf("open sqlite %s: %v", name, err)
		http.NotFound(w, r)
		return
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, "SELECT * FROM "+quoteSQLiteIdent(member))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		http.Error(w, "cannot read table", http.StatusInternalServerError)
		return
	}

	writeCSV(w, r, member, func(cw *csv.Writer) error {
		if err := cw.Write(cols); err != nil {
			return err
		}
		for rows.Next() {
			cells, err := scanSQLiteRow(rows, len(cols), csvSQLiteValue)
			if err != nil {
				return err
			}
			if err := cw.Write(cells); err != nil {
				return err
			}
		}
		return rows.Err()
	})
}

// writeCSV streams a member as text/csv; the write callback runs after
// headers are committed, so failures mid-stream can only be logged.
func writeCSV(w http.ResponseWriter, r *http.Request, member string, write func(*csv.Writer) error) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", member+".csv"))
	if r.Method == http.MethodHead {
		return
	}
	cw := csv.NewWriter(w)
	if err := write(cw); err != nil {
		log.Printf("write csv for %s: %v", member, err)
		return
	}
	cw.Flush()
}

func (s fileServer) openXLSX(name string, info fs.FileInfo) (*excelize.File, error) {
	if info.Size() > maxXLSXBytes {
		return nil, fmt.Errorf("workbook too large (%d bytes)", info.Size())
	}
	data, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		return nil, err
	}
	return excelize.OpenReader(bytes.NewReader(data))
}

func (s fileServer) xlsxMembers(name string, info fs.FileInfo) (members []containerMember, summary, queryHint string, err error) {
	wb, err := s.openXLSX(name, info)
	if err != nil {
		return nil, "", "", err
	}
	defer wb.Close()

	var total int
	hintSeen := map[string]bool{}
	for _, sheet := range wb.GetSheetList() {
		rows, err := wb.GetRows(sheet)
		if err != nil {
			return nil, "", "", err
		}
		rows = dropLeadingEmptyRows(rows)
		n := max(len(rows)-1, 0)
		total += n
		members = append(members, containerMember{Name: sheet, Detail: fmt.Sprintf("%d row%s", n, plural(n))})
		// Mirror xlsxMemoryDB's table construction so the hint names a
		// table the query database actually has: dataless sheets are
		// skipped, and idents dedup in sheet order.
		if len(rows) > 0 {
			if ident := tableIdent(sheet, hintSeen); queryHint == "" {
				queryHint = ident
			}
		}
	}
	summary = fmt.Sprintf("%d sheet%s · %d row%s", len(members), plural(len(members)), total, plural(total))
	return members, summary, queryHint, nil
}

// dropLeadingEmptyRows discards blank rows above a sheet's data, so a sheet
// whose contents start below row 1 (a common layout when a chart or title
// occupies the top) yields its first populated row as the header rather than
// a blank one.
func dropLeadingEmptyRows(rows [][]string) [][]string {
	for len(rows) > 0 {
		for _, cell := range rows[0] {
			if cell != "" {
				return rows
			}
		}
		rows = rows[1:]
	}
	return rows
}

// memTable is one table bound for the in-memory query database: a csv/tsv
// file's parsed rows, or one xlsx sheet.
type memTable struct {
	name   string
	header []string
	rows   [][]string
}

// stagedDBCache holds the most recently staged in-memory query database,
// keyed by the source file's identity, so a run of queries against one
// unchanged file doesn't rebuild the staging database (re-parse, type
// inference, row-by-row insert) on every keystroke. Single-slot:
// interactive querying works one file at a time. Entries are refcounted so
// an eviction never closes a database mid-query.
var stagedDBCache = struct {
	sync.Mutex
	key string
	ent *stagedDBEntry
}{}

type stagedDBEntry struct {
	db      *sql.DB
	refs    int
	evicted bool
}

func (e *stagedDBEntry) release() {
	stagedDBCache.Lock()
	e.refs--
	orphaned := e.evicted && e.refs == 0
	stagedDBCache.Unlock()
	if orphaned {
		e.db.Close()
	}
}

// memDBKey identifies a file's content for the staging cache: the same path
// with a changed size or mtime stages afresh.
func (s fileServer) memDBKey(name string, info fs.FileInfo) string {
	return fmt.Sprintf("%s/%s|%d|%d", s.base, name, info.Size(), info.ModTime().UnixNano())
}

// cachedMemoryDB returns the staged database for key, building it via build
// on a cache miss. The cache owns the handle; the returned cleanup just
// releases the caller's reference.
func cachedMemoryDB(ctx context.Context, key string, build func(context.Context) (*sql.DB, error)) (*sql.DB, func(), error) {
	stagedDBCache.Lock()
	if stagedDBCache.ent != nil && stagedDBCache.key == key {
		ent := stagedDBCache.ent
		ent.refs++
		stagedDBCache.Unlock()
		return ent.db, ent.release, nil
	}
	stagedDBCache.Unlock()

	db, err := build(ctx)
	if err != nil {
		return nil, nil, err
	}

	ent := &stagedDBEntry{db: db, refs: 1}
	stagedDBCache.Lock()
	if stagedDBCache.ent != nil && stagedDBCache.key == key {
		// A concurrent request staged the same file first; use that one.
		prev := stagedDBCache.ent
		prev.refs++
		stagedDBCache.Unlock()
		db.Close()
		return prev.db, prev.release, nil
	}
	var orphan *sql.DB
	if old := stagedDBCache.ent; old != nil {
		old.evicted = true
		if old.refs == 0 {
			orphan = old.db
		}
	}
	stagedDBCache.key, stagedDBCache.ent = key, ent
	stagedDBCache.Unlock()
	if orphan != nil {
		orphan.Close()
	}
	return db, ent.release, nil
}

// loadMemoryDB builds an in-memory sqlite database from tabular data, one
// table per memTable, so csv/tsv files and xlsx workbooks answer the same
// query box that sqlite databases do. Header cells become column names
// (sanitized and deduplicated; blanks become c1, c2, …), and a column whose
// non-empty cells all parse as integers or reals gets that type, so sums
// and sorts behave numerically. Sources are small (the csv and xlsx viewer
// caps); the build runs under a heavyweight-work slot with a timeout. Once
// loaded it is locked with PRAGMA query_only, matching the read-only
// stance of the on-disk sqlite path.
func loadMemoryDB(ctx context.Context, tables []memTable) (*sql.DB, func(), error) {
	release, ok := acquireHeavy(ctx)
	if !ok {
		return nil, nil, fmt.Errorf("server busy: %w", ctx.Err())
	}
	defer release()

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		return nil, nil, err
	}
	// The pool must stay one connection: every new connection to :memory:
	// would open its own fresh, empty database.
	db.SetMaxOpenConns(1)
	cleanup := func() { db.Close() }

	for _, t := range tables {
		if err := loadMemTable(ctx, db, t); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	if _, err := db.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		cleanup()
		return nil, nil, err
	}
	return db, cleanup, nil
}

func loadMemTable(ctx context.Context, db *sql.DB, t memTable) error {
	width := len(t.header)
	for _, row := range t.rows {
		width = max(width, len(row))
	}
	if width == 0 {
		return fmt.Errorf("table %s has no columns", t.name)
	}

	names := columnNames(t.header, width)
	types := columnTypes(t.rows, width)
	defs := make([]string, width)
	placeholders := make([]string, width)
	for i := range defs {
		defs[i] = quoteSQLiteIdent(names[i]) + " " + types[i]
		placeholders[i] = "?"
	}
	table := quoteSQLiteIdent(t.name)
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" ("+strings.Join(defs, ", ")+")"); err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO "+table+" VALUES ("+strings.Join(placeholders, ", ")+")")
	if err != nil {
		return err
	}
	defer stmt.Close()
	args := make([]any, width)
	for _, row := range t.rows {
		for i := 0; i < width; i++ {
			cell := ""
			if i < len(row) {
				cell = row[i]
			}
			args[i] = sqlCellValue(cell, types[i])
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// columnNames sanitizes header cells into unique, non-empty column names.
func columnNames(header []string, width int) []string {
	names := make([]string, width)
	seen := map[string]bool{}
	for i := range names {
		name := ""
		if i < len(header) {
			name = strings.TrimSpace(header[i])
		}
		if name == "" {
			name = fmt.Sprintf("c%d", i+1)
		}
		base := name
		for n := 2; seen[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s_%d", base, n)
		}
		seen[strings.ToLower(name)] = true
		names[i] = name
	}
	return names
}

// columnTypes infers INTEGER, REAL, or TEXT per column: the narrowest type
// every non-empty cell satisfies, TEXT for mixed or all-empty columns.
func columnTypes(rows [][]string, width int) []string {
	types := make([]string, width)
	for c := range types {
		isInt, isReal, any := true, true, false
		for _, row := range rows {
			if c >= len(row) || row[c] == "" {
				continue
			}
			any = true
			cell := strings.TrimSpace(row[c])
			if isInt {
				if _, err := strconv.ParseInt(cell, 10, 64); err != nil {
					isInt = false
				}
			}
			if isReal {
				if _, err := strconv.ParseFloat(cell, 64); err != nil {
					isReal = false
				}
			}
			if !isInt && !isReal {
				break
			}
		}
		switch {
		case any && isInt:
			types[c] = "INTEGER"
		case any && isReal:
			types[c] = "REAL"
		default:
			types[c] = "TEXT"
		}
	}
	return types
}

// sqlCellValue converts one cell for insertion: numeric columns store real
// numbers with empty cells as NULL, text columns the string as written.
func sqlCellValue(cell, typ string) any {
	if typ == "TEXT" {
		return cell
	}
	cell = strings.TrimSpace(cell)
	if cell == "" {
		return nil
	}
	if typ == "INTEGER" {
		if n, err := strconv.ParseInt(cell, 10, 64); err == nil {
			return n
		}
	}
	if f, err := strconv.ParseFloat(cell, 64); err == nil {
		return f
	}
	return cell
}

// xlsxMemoryDB loads every sheet of a workbook into an in-memory sqlite
// database, one table per sheet, so a workbook listing's query box can
// join across sheets. Sheet names sanitize to identifiers (tableIdent), so
// "Q1 Sales" is queried as Q1_Sales, without quoting.
func (s fileServer) xlsxMemoryDB(ctx context.Context, name string, info fs.FileInfo) (*sql.DB, func(), error) {
	release, ok := acquireHeavy(ctx)
	if !ok {
		return nil, nil, fmt.Errorf("server busy: %w", ctx.Err())
	}

	wb, err := s.openXLSX(name, info)
	if err != nil {
		release()
		return nil, nil, err
	}

	var tables []memTable
	seen := map[string]bool{}
	totalCells := 0
	for _, sheet := range wb.GetSheetList() {
		rows, err := wb.GetRows(sheet)
		if err != nil {
			wb.Close()
			release()
			return nil, nil, err
		}
		rows = dropLeadingEmptyRows(rows)
		if len(rows) == 0 {
			continue
		}
		for _, row := range rows {
			totalCells += len(row)
		}
		if totalCells > maxXLSXQueryCells {
			wb.Close()
			release()
			return nil, nil, fmt.Errorf("workbook too large to query (over %d cells)", int64(maxXLSXQueryCells))
		}
		tables = append(tables, memTable{name: tableIdent(sheet, seen), header: rows[0], rows: rows[1:]})
	}
	wb.Close()
	release() // loadMemoryDB takes its own slot
	if len(tables) == 0 {
		return nil, nil, errors.New("workbook has no data to query")
	}
	return loadMemoryDB(ctx, tables)
}

// queryHintName renders a table name the way it would be typed in a
// query: bare when it is a plain identifier, quoted otherwise.
func queryHintName(name string) string {
	if name == "" {
		return ""
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return quoteSQLiteIdent(name)
		}
	}
	return name
}

// tableIdent turns a sheet name into a SQL-friendly table name — anything
// outside [A-Za-z0-9_] becomes an underscore, and a leading digit gets an
// s_ prefix — deduplicating via seen.
func tableIdent(name string, seen map[string]bool) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	ident := b.String()
	if ident == "" || (ident[0] >= '0' && ident[0] <= '9') {
		ident = "s_" + ident
	}
	base := ident
	for n := 2; seen[strings.ToLower(ident)]; n++ {
		ident = fmt.Sprintf("%s_%d", base, n)
	}
	seen[strings.ToLower(ident)] = true
	return ident
}

// openSQLite opens a database read-only, with PRAGMA query_only on top:
// mode=ro makes the main database file unwritable, and query_only blocks
// changes to anything else a statement might reach (see readOnlySQL for the
// statement-level screening above that). On-disk databases are opened in
// place, with no size limit — sqlite pages in only what a query touches.
// Archive-backed databases are copied to a temp file first (the driver
// needs a real path), capped at maxSQLiteBytes and under a heavyweight-work
// slot; the returned cleanup closes the handle and removes any copy.
func (s fileServer) openSQLite(ctx context.Context, name string, info fs.FileInfo) (*sql.DB, func(), error) {
	if s.dir != "" {
		dsn := &url.URL{
			Scheme:   "file",
			Path:     filepath.ToSlash(filepath.Join(s.dir, filepath.FromSlash(name))),
			RawQuery: "mode=ro&_query_only=1",
		}
		db, err := sql.Open("sqlite", dsn.String())
		if err == nil {
			if err = db.Ping(); err == nil {
				return db, func() { db.Close() }, nil
			}
			db.Close()
		}
		log.Printf("open sqlite %s in place: %v (falling back to copy)", name, err)
	}

	if info.Size() > maxSQLiteBytes {
		return nil, nil, fmt.Errorf("database too large (%d bytes)", info.Size())
	}

	release, ok := acquireHeavy(ctx)
	if !ok {
		return nil, nil, fmt.Errorf("server busy: %w", ctx.Err())
	}
	defer release()

	src, err := s.fsys.Open(name)
	if err != nil {
		return nil, nil, err
	}
	defer src.Close()

	tmp, err := os.CreateTemp("", "fb-sqlite-*.db")
	if err != nil {
		return nil, nil, err
	}
	removeTmp := func() {
		if err := os.Remove(tmp.Name()); err != nil {
			log.Printf("remove temp db %s: %v", tmp.Name(), err)
		}
	}

	n, err := io.Copy(tmp, io.LimitReader(src, maxSQLiteBytes+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n > maxSQLiteBytes {
		err = fmt.Errorf("database exceeds %d bytes", int64(maxSQLiteBytes))
	}
	if err != nil {
		removeTmp()
		return nil, nil, err
	}

	db, err := sql.Open("sqlite", "file:"+tmp.Name()+"?mode=ro&immutable=1&_query_only=1")
	if err != nil {
		removeTmp()
		return nil, nil, err
	}
	return db, func() { db.Close(); removeTmp() }, nil
}

// sqliteMemberList lists tables and views, and formats the summary line for
// the listing header. With withStats it also computes each member's
// row/column counts and footprint synchronously — appropriate only for small
// (archive-backed) databases; large on-disk ones get their stats (and the
// summary's row/byte totals) filled in asynchronously by statsJS instead.
func sqliteMemberList(ctx context.Context, db *sql.DB, withStats bool) ([]containerMember, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, `SELECT name, type FROM sqlite_master
		WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var members []containerMember
	var kinds []string
	for rows.Next() {
		var m containerMember
		var kind string
		if err := rows.Scan(&m.Name, &kind); err != nil {
			return nil, "", err
		}
		members = append(members, m)
		kinds = append(kinds, kind)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	var tables, views int
	for _, kind := range kinds {
		if kind == "view" {
			views++
		} else {
			tables++
		}
	}
	summary := fmt.Sprintf("%d table%s", tables, plural(tables))
	if views > 0 {
		summary += fmt.Sprintf(" · %d view%s", views, plural(views))
	}

	var totalRows, totalSize int64
	for i := range members {
		if withStats {
			st := sqliteTableStat(ctx, db, members[i].Name, kinds[i])
			members[i].Detail, members[i].Bytes = st.Detail, st.Bytes
			totalRows += st.Rows
			totalSize += st.Size
		} else {
			members[i].Detail = kinds[i]
		}
	}
	if withStats {
		summary += fmt.Sprintf(" · %d row%s", totalRows, plural(int(totalRows)))
		if totalSize > 0 {
			summary += " · " + humanSize(totalSize)
		}
	}
	return members, summary, nil
}

// sqliteStat is one member's listing metadata: formatted detail and
// footprint strings for the listing row, plus the raw numbers so statsJS
// can total them across tables for the summary line.
type sqliteStat struct {
	Detail string `json:"detail"`
	Bytes  string `json:"bytes"`
	Rows   int64  `json:"rows"`
	Size   int64  `json:"size"`
}

// sqliteTableStat computes one member's listing metadata: "N rows × M
// columns" (prefixed for views) and its on-disk footprint including indexes
// via dbstat. The caller bounds ctx with a timeout.
func sqliteTableStat(ctx context.Context, db *sql.DB, member, kind string) sqliteStat {
	st := sqliteStat{Detail: kind}

	var size int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(s.pgsize), 0)
		FROM dbstat('main', 1) s JOIN sqlite_master m ON s.name = m.name
		WHERE m.tbl_name = ?`, member).Scan(&size); err == nil && size > 0 {
		st.Size = size
		st.Bytes = humanSize(size)
	}

	var count int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoteSQLiteIdent(member)).Scan(&count); err != nil {
		return st // e.g. a view over a missing table
	}
	var cols int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?)", member).Scan(&cols); err != nil {
		return st
	}

	st.Rows = count
	st.Detail = fmt.Sprintf("%d row%s × %d column%s", count, plural(int(count)), cols, plural(cols))
	if kind == "view" {
		st.Detail = "view · " + st.Detail
	}
	return st
}

// serveSQLiteStat answers the async stat fetches issued by statsJS: metadata
// for a single table as JSON.
func (s fileServer) serveSQLiteStat(w http.ResponseWriter, r *http.Request, name string, info fs.FileInfo) {
	member := r.URL.Query().Get("stat")

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	db, cleanup, err := s.openSQLite(ctx, name, info)
	if err != nil {
		http.Error(w, "cannot open database", http.StatusInternalServerError)
		return
	}
	defer cleanup()

	var kind string
	if err := db.QueryRowContext(ctx, "SELECT type FROM sqlite_master WHERE name = ?", member).Scan(&kind); err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(sqliteTableStat(ctx, db, member, kind))
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// readOnlyQueryMessage explains a rejected query-box submission.
const readOnlyQueryMessage = "only single read-only queries (SELECT, WITH, EXPLAIN) are allowed"

// readOnlySQL reports whether query is a single read-only statement, for the
// SQL query box: the first keyword must be SELECT, WITH, or EXPLAIN, and no
// second statement may follow (a lone trailing semicolon is fine). The
// driver executes every statement of a multi-statement script, and the
// read-only open mode does not stop file-writing statements like
// VACUUM INTO or ATTACH + CREATE TABLE on the attached database — so this
// screening runs before the query reaches sqlite at all. openSQLite's
// mode=ro and _query_only=1 are the enforcement layer beneath it.
func readOnlySQL(query string) bool {
	s := skipSQLTrivia(query)
	i := 0
	for i < len(s) && (s[i] >= 'a' && s[i] <= 'z' || s[i] >= 'A' && s[i] <= 'Z') {
		i++
	}
	switch strings.ToUpper(s[:i]) {
	case "SELECT", "WITH", "EXPLAIN":
	default:
		return false
	}
	semi := firstTopLevelSemicolon(s[i:])
	return semi < 0 || skipSQLTrivia(s[i:][semi+1:]) == ""
}

// skipSQLTrivia removes leading whitespace and SQL comments (-- line and
// block comments).
func skipSQLTrivia(s string) string {
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "--"):
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return ""
			}
			s = s[nl+1:]
		case strings.HasPrefix(s, "/*"):
			end := strings.Index(s, "*/")
			if end < 0 {
				return ""
			}
			s = s[end+2:]
		default:
			return s
		}
	}
}

// firstTopLevelSemicolon returns the index of the first semicolon outside
// string literals, quoted identifiers, and comments, or -1 if there is none.
func firstTopLevelSemicolon(s string) int {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			i++
			for i < len(s) {
				if s[i] == q {
					if i+1 < len(s) && s[i+1] == q { // doubled quote = escape
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '[': // bracket-quoted identifier
			for i+1 < len(s) && s[i+1] != ']' {
				i++
			}
			i++
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				for i < len(s) && s[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				end := strings.Index(s[i+2:], "*/")
				if end < 0 {
					return -1
				}
				i += 2 + end + 1
			}
		case ';':
			return i
		}
	}
	return -1
}

func scanSQLiteRows[T any](rows *sql.Rows, cols int, format func(any) T) ([][]T, error) {
	var body [][]T
	for rows.Next() {
		cells, err := scanSQLiteRow(rows, cols, format)
		if err != nil {
			return nil, err
		}
		body = append(body, cells)
	}
	return body, rows.Err()
}

func scanSQLiteRow[T any](rows *sql.Rows, cols int, format func(any) T) ([]T, error) {
	holders := make([]any, cols)
	for i := range holders {
		holders[i] = new(any)
	}
	if err := rows.Scan(holders...); err != nil {
		return nil, err
	}
	cells := make([]T, cols)
	for i, h := range holders {
		cells[i] = format(*h.(*any))
	}
	return cells, nil
}

// csvSQLiteValue formats a value for CSV export: faithful, no truncation.
func csvSQLiteValue(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(val)
	default:
		return fmt.Sprint(val)
	}
}

// maxCellChars keeps giant text or blob columns from wrecking the table.
const maxCellChars = 200

// displayCell shapes one cell for table display, cutting text longer than
// maxCellChars. Cells cut from plain text are marked Cut so the table can
// link to the full content; text with binary junk just keeps the ellipsis.
// Cells whose text is an http(s) URL link out to it (a cut cell's visible
// prefix still links to the full URL).
func displayCell(text string) tableCell {
	link := cellURL(text)
	runes := []rune(text)
	if len(runes) <= maxCellChars {
		return tableCell{Text: text, Link: link}
	}
	if !isPlainText([]byte(text)) {
		return tableCell{Text: string(runes[:maxCellChars]) + "…"}
	}
	return tableCell{Text: string(runes[:maxCellChars]), Cut: true, Link: link}
}

// cellURL returns the URL a cell's text names — the text, trimmed, when it
// is a single well-formed absolute http(s) URL — or "" otherwise.
func cellURL(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return trimmed
}

// displayCells applies displayCell across raw string rows.
func displayCells(rows [][]string) [][]tableCell {
	out := make([][]tableCell, len(rows))
	for i, cells := range rows {
		out[i] = make([]tableCell, len(cells))
		for j, text := range cells {
			out[i][j] = displayCell(text)
		}
	}
	return out
}

func formatSQLiteValue(v any) tableCell {
	switch val := v.(type) {
	case nil:
		return tableCell{Text: "NULL"}
	case []byte:
		if !isPlainText(val) {
			return tableCell{Text: fmt.Sprintf("(%d-byte blob)", len(val))}
		}
		return displayCell(string(val))
	default:
		return displayCell(fmt.Sprint(val))
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

var tableTemplate = template.Must(template.New("table").Parse(dataTableDefine + `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0 auto;
    max-width: 70em;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
` + dataTableCSS + `</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<span class="file">{{.Title}}</span><a class="raw" href="{{.RawHref}}">raw</a></nav>
{{if .Summary}}<p class="summary">{{.Summary}}</p>
{{end}}{{if .QueryForm}}<form class="query" method="get" action="">
<input type="text" name="q" value="{{.Query}}" placeholder="SQL query against table t, e.g. select * from t limit 10" spellcheck="false" autocomplete="off">
</form>
{{with .QueryError}}<p class="queryerror">{{.}}</p>
{{end}}{{end}}{{range .Sheets}}{{template "datatable" .}}{{end}}{{if .Schema}}<h2 class="sheet">schema</h2>
<div class="schema">{{.Schema}}</div>
{{end}}` + cellFocusJS + pageFooter + `</body>
</html>
`))

// renderCellView renders the full text of one table cell: header and cells
// are the column names and the complete (untruncated) row, row and col the
// cell's 1-based display coordinates, and backHref the table view to return
// to. Only plain-text cells are served.
func (s fileServer) renderCellView(w http.ResponseWriter, r *http.Request, info fs.FileInfo, crumbs []crumb, title string, header, cells []string, row, col int, backHref string) {
	if col > len(cells) {
		http.NotFound(w, r)
		return
	}
	text := cells[col-1]
	if !isPlainText([]byte(text)) {
		http.NotFound(w, r)
		return
	}

	where := fmt.Sprintf("row %d, column %d", row, col)
	if col <= len(header) && header[col-1] != "" {
		where += fmt.Sprintf(" (%s)", header[col-1])
	}
	chars := len([]rune(text))
	page := cellPage{
		Title:  title,
		Crumbs: crumbs,
		Where:  where,
		Detail: fmt.Sprintf("%d character%s", chars, plural(chars)),
		// The fragment carries the coordinates back so the table view can
		// scroll the cell into view instead of resetting to the top left.
		BackHref: fmt.Sprintf("%s#cell=%d,%d", backHref, row, col),
		Text:     text,
		Link:     cellURL(text),
	}

	var buf bytes.Buffer
	if err := cellTemplate.Execute(&buf, page); err != nil {
		log.Printf("render cell %s: %v", title, err)
		http.Error(w, "cannot render cell", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "cell.html", info.ModTime(), bytes.NewReader(buf.Bytes()))
}

type cellPage struct {
	Title    string // the table's name in the nav, linking back to it
	Crumbs   []crumb
	Where    string // cell coordinates, e.g. `row 3, column 2 (email)`
	Detail   string
	BackHref string
	Text     string
	Link     string // external URL the text names, when it names one
}

var cellTemplate = template.Must(template.New("cell").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Where}} — {{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0 auto;
    max-width: 70em;
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  nav { margin-bottom: 1rem; font-size: 1.1rem; }
  nav a { font-weight: 600; }
  nav span.sep { color: #57606a; }
  nav span.file { font-weight: 600; }
  p.summary { color: #57606a; font-size: 0.85rem; }
  pre.cell {
    border: 1px solid #d0d7de;
    background-color: #fff;
    padding: 0.75rem 1rem;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav>{{range $i, $c := .Crumbs}}{{if gt $i 1}}<span class="sep">/</span>{{end}}<a href="{{$c.Href}}">{{$c.Name}}</a>{{end}}{{if gt (len .Crumbs) 1}}<span class="sep">/</span>{{end}}<a href="{{.BackHref}}">{{.Title}}</a><span class="sep">/</span><span class="file">{{.Where}}</span></nav>
<p class="summary">{{.Detail}} — <a href="{{.BackHref}}">&larr; back to table</a></p>
<pre class="cell">{{if .Link}}<a href="{{.Link}}" target="_blank" rel="noopener">{{.Text}}</a>{{else}}{{.Text}}{{end}}</pre>
` + pageFooter + `</body>
</html>
`))

func (s fileServer) serveDirectory(w http.ResponseWriter, r *http.Request, name string) {
	if !strings.HasSuffix(r.URL.Path, "/") {
		u := *r.URL
		u.Path += "/"
		http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
		return
	}

	entries, err := fs.ReadDir(s.fsys, name)
	if err != nil {
		http.Error(w, "cannot read directory", http.StatusInternalServerError)
		return
	}

	key, desc := normalizeSort(r.URL.Query())
	full := s.displayPath(name)
	page := directoryPage{
		Title:     "/" + strings.TrimSuffix(strings.TrimPrefix(full+"/", "./"), "/"),
		Crumbs:    s.breadcrumbs(name),
		Blurb:     s.readBlurb(name, entries),
		SortLinks: sortLinks(key, desc),
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(path.Ext(viewName(entry.Name())), ".eml") {
			page.InboxHref = "?view=inbox"
			break
		}
	}
	if s.base != "" {
		page.RawHref = (&url.URL{Path: s.base, RawQuery: "raw=1"}).String()
	}
	if name != "." || s.base != "" {
		page.Entries = append(page.Entries, dirEntryView{Name: "..", Href: "../", IsDir: true})
	}

	items := make([]dirItem, 0, len(entries))
	for _, entry := range entries {
		info, _ := entry.Info()
		items = append(items, dirItem{entry: entry, info: info})
	}
	sortDirItems(items, key, desc)

	var worktree *worktreeStatus
	if s.dir != "" {
		if worktree = s.worktreeStatusFor(r.Context(), name); worktree != nil {
			page.GitLine = worktree.statusLine()
		}
	}

	var dirs, files int
	var total int64
	for _, item := range items {
		entry := item.entry
		view := dirEntryView{Name: entry.Name(), Href: (&url.URL{Path: entry.Name()}).String()}
		if worktree != nil {
			view.Git = worktree.entryStatus(entry.Name(), entry.IsDir())
		}
		if entry.IsDir() {
			view.Name += "/"
			view.Href += "/"
			view.IsDir = true
			view.Blurb = s.readBlurb(path.Join(name, entry.Name()), nil)
		} else if item.info != nil {
			view.Size = humanSize(item.info.Size())
		}
		if item.info != nil && !item.info.ModTime().IsZero() {
			view.ModTime = item.info.ModTime().Format("2006-01-02 15:04")
		}
		if strings.HasPrefix(entry.Name(), ".") {
			page.Dotted = append(page.Dotted, view)
			continue
		}
		page.Entries = append(page.Entries, view)
		if entry.IsDir() {
			dirs++
		} else {
			files++
			if item.info != nil {
				total += item.info.Size()
			}
		}
	}
	page.Summary = listingSummary(dirs, files, total)

	// Files git reports but the directory no longer holds are deletions:
	// give them ghost rows so a deleted file stays visible where it was.
	// A vanished subdirectory git still has entries under gets one too.
	if worktree != nil {
		seen := make(map[string]bool, len(entries))
		for _, entry := range entries {
			seen[entry.Name()] = true
		}
		var ghosts []dirEntryView
		for name, st := range worktree.files {
			if !seen[name] {
				ghosts = append(ghosts, dirEntryView{Name: name, Ghost: true, Git: st})
			}
		}
		for name, c := range worktree.dirs {
			if !seen[name] && c.any() {
				ghosts = append(ghosts, dirEntryView{Name: name + "/", IsDir: true, Ghost: true, Git: c.badge()})
			}
		}
		sort.Slice(ghosts, func(i, j int) bool { return ghosts[i].Name < ghosts[j].Name })
		for _, g := range ghosts {
			if strings.HasPrefix(g.Name, ".") {
				page.Dotted = append(page.Dotted, g)
			} else {
				page.Entries = append(page.Entries, g)
			}
		}
	}

	if about := findNamed(entries, aboutNames); about != "" {
		full := path.Join(name, about)
		if strings.EqualFold(path.Ext(about), ".md") {
			if html := s.previewMarkdown(r.Context(), full); html != "" {
				page.AboutName = about
				page.About = html
			}
		} else if text, ok := s.previewText(full); ok {
			page.AboutName = about
			page.AboutText = strings.TrimSpace(text)
		}
	}

	if readme := findNamed(entries, readmeNames); readme != "" {
		full := path.Join(name, readme)
		if strings.EqualFold(path.Ext(readme), ".md") {
			if html := s.previewMarkdown(r.Context(), full); html != "" {
				page.ReadmeName = readme
				page.Readme = html
			}
		} else if text, ok := s.previewText(full); ok {
			page.ReadmeName = readme
			page.ReadmeText = text
		}
	}

	if s.dir != "" && isGitDirListing(entries) {
		page.Git = gitSection(r.Context(), filepath.Join(s.dir, filepath.FromSlash(name)))
	}

	var buf bytes.Buffer
	if err := directoryTemplate.Execute(&buf, page); err != nil {
		log.Printf("render directory %s: %v", name, err)
		http.Error(w, "cannot render directory", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(buf.Bytes()))
}

// isGitDirListing reports whether a directory listing looks like a git
// repository directory — a .git directory or a bare repository — by the
// presence of a HEAD file plus objects and refs directories.
func isGitDirListing(entries []fs.DirEntry) bool {
	var head, objects, refs bool
	for _, e := range entries {
		switch e.Name() {
		case "HEAD":
			head = !e.IsDir()
		case "objects":
			objects = e.IsDir()
		case "refs":
			refs = e.IsDir()
		}
	}
	return head && objects && refs
}

type gitCommitView struct {
	Hash    string
	Date    string
	Author  string
	Subject string
}

type gitView struct {
	Head    string   // "branch main", "detached HEAD at abc1234", ...
	Facts   []string // "12 commits", "3 branches", "2 tags", "4.5 MB of objects"
	Remotes []string // "origin: ssh://..."
	Commits []gitCommitView
}

// gitCommand builds a git invocation for fb's read-only repository probes.
// Browsing is the trigger for these commands, and the repository itself may
// be hostile (an extracted archive preserves .git/config and .git/hooks), so
// anything repo config could turn into command execution is pinned off:
// core.fsmonitor hooks run arbitrary commands during git status, and the
// global/system config and attributes files are untrusted input too.
func gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{
		"-c", "core.fsmonitor=false",
		"-c", "core.attributesFile=/dev/null",
	}, args...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"LC_ALL=C",
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// Apple's /usr/bin/git is a launcher that can offer to install developer tools.
// Optional repository annotations must never trigger that installer while a
// user browses files on a Mac without Xcode or Command Line Tools.
func gitAvailable(ctx context.Context) bool {
	git, err := exec.LookPath("git")
	if err != nil {
		return false
	}
	if runtime.GOOS == "darwin" && git == "/usr/bin/git" {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "/usr/bin/xcode-select", "-p").Run() == nil
	}
	return true
}

// gitOutput runs one git command against a repository directory and returns
// its trimmed stdout.
func gitOutput(ctx context.Context, gitDir string, args ...string) (string, error) {
	cmd := gitCommand(ctx, append([]string{"--git-dir", gitDir}, args...)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func countNoun(n int64, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// gitSection summarizes a git repository directory for the bottom of its
// listing page: where HEAD points, repository-level counts, remotes, and
// the most recent commits. Each probe degrades independently, so a bare,
// empty, or odd repository still shows whatever applies.
func gitSection(ctx context.Context, gitDir string) *gitView {
	if !gitAvailable(ctx) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	view := &gitView{}

	head, err := gitOutput(ctx, gitDir, "rev-parse", "--abbrev-ref", "HEAD")
	switch {
	case err != nil:
		view.Head = "unborn HEAD"
	case head == "HEAD":
		view.Head = "detached HEAD"
		if short, err := gitOutput(ctx, gitDir, "rev-parse", "--short", "HEAD"); err == nil {
			view.Head += " at " + short
		}
	default:
		view.Head = "branch " + head
	}

	if out, err := gitOutput(ctx, gitDir, "rev-list", "--count", "HEAD"); err == nil {
		if n, err := strconv.ParseInt(out, 10, 64); err == nil {
			view.Facts = append(view.Facts, countNoun(n, "commit", "commits"))
		}
	} else {
		view.Facts = append(view.Facts, "no commits yet")
	}
	countRefs := func(space, singular, plural string) {
		out, err := gitOutput(ctx, gitDir, "for-each-ref", "--format=%(refname)", space)
		if err != nil {
			return
		}
		var n int64
		if out != "" {
			n = int64(strings.Count(out, "\n") + 1)
		}
		view.Facts = append(view.Facts, countNoun(n, singular, plural))
	}
	countRefs("refs/heads", "branch", "branches")
	countRefs("refs/tags", "tag", "tags")
	if out, err := gitOutput(ctx, gitDir, "count-objects", "-v"); err == nil {
		var kib int64
		for _, line := range strings.Split(out, "\n") {
			key, val, ok := strings.Cut(line, ": ")
			if ok && (key == "size" || key == "size-pack") {
				if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
					kib += n
				}
			}
		}
		view.Facts = append(view.Facts, humanSize(kib*1024)+" of objects")
	}

	if out, err := gitOutput(ctx, gitDir, "config", "--get-regexp", `^remote\..*\.url$`); err == nil {
		for _, line := range strings.Split(out, "\n") {
			key, u, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
			view.Remotes = append(view.Remotes, name+": "+u)
		}
	}

	const logFormat = "%h%x09%ad%x09%an%x09%s"
	if out, err := gitOutput(ctx, gitDir, "log", "-n", "8", "--format="+logFormat, "--date=format:%Y-%m-%d %H:%M"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			parts := strings.SplitN(line, "\t", 4)
			if len(parts) == 4 {
				view.Commits = append(view.Commits, gitCommitView{Hash: parts[0], Date: parts[1], Author: parts[2], Subject: parts[3]})
			}
		}
	}

	return view
}

// gitFileStatus is one listing entry's relationship to its git worktree,
// ready for the template: a short colored badge after the name with a
// hover description. The zero value renders nothing (clean tracked files,
// non-repo listings).
type gitFileStatus struct {
	Badge string // "M", "?", "i", "●", ... ; "" for none
	Class string // CSS color class: conflict, modified, staged, untracked, ignored
	Title string // hover description of the state
}

// gitStatusItem is one fragment of the repo-root "git:" line; Bad marks
// the states worth noticing (dirty counts, ahead/behind).
type gitStatusItem struct {
	Text string
	Bad  bool
}

// gitDirCounts aggregates the states found beneath one subdirectory of a
// listing (and, summed, beneath the listing itself).
type gitDirCounts struct {
	conflicts, staged, modified, deleted, untracked int
}

func (c *gitDirCounts) any() bool {
	return c.conflicts+c.staged+c.modified+c.deleted+c.untracked > 0
}

// facts renders the nonzero counts as "2 modified, 1 untracked" fragments.
func (c *gitDirCounts) facts() []string {
	var out []string
	add := func(n int, noun string) {
		if n > 0 {
			out = append(out, fmt.Sprintf("%d %s", n, noun))
		}
	}
	add(c.conflicts, "unmerged")
	add(c.modified, "modified")
	add(c.deleted, "deleted")
	add(c.staged, "staged")
	add(c.untracked, "untracked")
	return out
}

// badge summarizes a subdirectory's contents as a small dot whose color
// follows the most urgent state within, described fully on hover.
func (c *gitDirCounts) badge() gitFileStatus {
	class := "untracked"
	switch {
	case c.conflicts > 0:
		class = "conflict"
	case c.modified+c.deleted+c.staged > 0:
		class = "modified"
	}
	return gitFileStatus{Badge: "●", Class: class, Title: strings.Join(c.facts(), ", ") + " within"}
}

// worktreeStatus is the parsed `git status` of one listing directory:
// per-entry states for its direct children, aggregated counts for its
// subdirectories, branch/upstream headers, and totals for the repo-root
// summary line.
type worktreeStatus struct {
	branch   string // branch.head: "main", "(detached)", ...
	oid      string // branch.oid, abbreviated
	upstream string // branch.upstream: "origin/main", "" when unset
	hasAB    bool   // branch.ab header present
	ahead    int
	behind   int
	files    map[string]gitFileStatus // direct children by entry name
	dirs     map[string]*gitDirCounts // subdirs with changes deeper down
	counts   gitDirCounts             // totals across the whole listing subtree
	all      gitFileStatus            // listing dir itself untracked/ignored: applies to every entry
	isRoot   bool                     // listing dir is the worktree root
}

// findWorktreeRoot walks up from an OS directory looking for a .git entry
// (directory, or file for linked worktrees and submodules) and returns the
// directory holding it. Paths inside a .git directory itself return "" —
// object and ref listings are not worktree files.
func findWorktreeRoot(dir string) string {
	for cur := dir; ; {
		if filepath.Base(cur) == ".git" {
			return ""
		}
		if fi, err := os.Stat(filepath.Join(cur, ".git")); err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// worktreeStatusFor runs git status scoped to one listing directory and
// parses it, or returns nil when the directory is not in a worktree (or
// git is missing, slow, or fails — annotations just don't appear).
// --no-optional-locks keeps browsing from ever writing to the repository.
func (s fileServer) worktreeStatusFor(ctx context.Context, name string) *worktreeStatus {
	osDir := filepath.Join(s.dir, filepath.FromSlash(name))
	root := findWorktreeRoot(osDir)
	if root == "" {
		return nil
	}
	if !gitAvailable(ctx) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := gitCommand(ctx, "-C", osDir,
		"--no-optional-locks", "status", "--porcelain=v2", "-z", "--branch", "--ignored=matching", "--", ".")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		log.Printf("git status in %s: %v", osDir, err)
		return nil
	}
	relDir := ""
	if rel, err := filepath.Rel(root, osDir); err == nil && rel != "." {
		relDir = filepath.ToSlash(rel)
	}
	ws := parseWorktreeStatus(out.String(), relDir)
	ws.isRoot = relDir == ""
	return ws
}

// parseWorktreeStatus decodes NUL-separated `git status --porcelain=v2`
// output, whose paths -z pins relative to the worktree root; relDir (the
// listing directory relative to that root, "" at the root itself) is
// stripped so entries key by listing name. Anything deeper than one level
// is aggregated into its top-level subdirectory's counts.
func parseWorktreeStatus(out, relDir string) *worktreeStatus {
	ws := &worktreeStatus{
		files: make(map[string]gitFileStatus),
		dirs:  make(map[string]*gitDirCounts),
	}
	tokens := strings.Split(out, "\x00")
	for i := 0; i < len(tokens); i++ {
		line := tokens[i]
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "# "); ok {
			key, val, _ := strings.Cut(rest, " ")
			switch key {
			case "branch.head":
				ws.branch = val
			case "branch.oid":
				if len(val) > 7 {
					val = val[:7]
				}
				ws.oid = val
			case "branch.upstream":
				ws.upstream = val
			case "branch.ab":
				if _, err := fmt.Sscanf(val, "+%d -%d", &ws.ahead, &ws.behind); err == nil {
					ws.hasAB = true
				}
			}
			continue
		}
		var xy, path string
		switch line[0] {
		case '1':
			fields := strings.SplitN(line, " ", 9)
			if len(fields) < 9 {
				continue
			}
			xy, path = fields[1], fields[8]
		case '2':
			fields := strings.SplitN(line, " ", 10)
			if len(fields) < 10 {
				continue
			}
			xy, path = fields[1], fields[9]
			i++ // the following token is the rename's original path
		case 'u':
			fields := strings.SplitN(line, " ", 11)
			if len(fields) < 11 {
				continue
			}
			xy, path = fields[1], fields[10]
		case '?', '!':
			xy, path = string(line[0]), line[2:]
		default:
			continue
		}
		if relDir != "" {
			if path == relDir+"/" {
				// The listing directory itself is untracked or ignored:
				// the state applies to everything in it.
				ws.all = fileStatusFor(xy)
				continue
			}
			rest, ok := strings.CutPrefix(path, relDir+"/")
			if !ok {
				continue
			}
			path = rest
		}
		ws.record(xy, path)
	}
	return ws
}

// record files one status entry under the direct child it belongs to,
// keeping both the per-entry state and the listing-wide totals.
func (ws *worktreeStatus) record(xy, path string) {
	name, isDir := strings.CutSuffix(path, "/")
	if child, _, nested := strings.Cut(name, "/"); nested {
		// Deeper than the listing: fold into the subdirectory's counts.
		// Ignored files inside tracked subdirectories are noise, not news.
		if xy != "!" {
			c := ws.dirs[child]
			if c == nil {
				c = &gitDirCounts{}
				ws.dirs[child] = c
			}
			c.count(xy)
			ws.counts.count(xy)
		}
		return
	}
	_ = isDir // untracked/ignored directories annotate like files
	ws.files[name] = fileStatusFor(xy)
	if xy != "!" {
		ws.counts.count(xy)
	}
}

func (c *gitDirCounts) count(xy string) {
	switch {
	case xy == "?":
		c.untracked++
	case len(xy) != 2: // conflict codes like "UU", "AA" have both set
	case xy[0] == 'U' || xy[1] == 'U' || xy == "AA" || xy == "DD":
		c.conflicts++
	case xy[1] == 'D':
		c.deleted++
	case xy[1] != '.':
		c.modified++
	default:
		c.staged++
	}
}

// stagedNouns names the staged states by their index letter for badge
// tooltips: "A" reads better as "new file" than as bare "added".
var stagedNouns = map[byte]string{
	'M': "modified", 'A': "new file", 'D': "deleted", 'R': "renamed", 'C': "copied", 'T': "type changed",
}

// fileStatusFor maps one porcelain XY code (or "?"/"!") to its badge.
func fileStatusFor(xy string) gitFileStatus {
	switch xy {
	case "?":
		return gitFileStatus{Badge: "?", Class: "untracked", Title: "untracked — not added to git"}
	case "!":
		return gitFileStatus{Badge: "i", Class: "ignored", Title: "gitignored"}
	}
	if len(xy) != 2 {
		return gitFileStatus{}
	}
	x, y := xy[0], xy[1]
	if x == 'U' || y == 'U' || xy == "AA" || xy == "DD" {
		return gitFileStatus{Badge: "!", Class: "conflict", Title: "merge conflict — unmerged"}
	}
	switch {
	case x != '.' && y != '.':
		return gitFileStatus{Badge: string(x) + string(y), Class: "modified", Title: "staged, with further unstaged changes"}
	case y != '.':
		noun := stagedNouns[y]
		if noun == "" {
			noun = "changed"
		}
		return gitFileStatus{Badge: string(y), Class: "modified", Title: noun + " — not staged"}
	case x != '.':
		noun := stagedNouns[x]
		if noun == "" {
			noun = "changed"
		}
		return gitFileStatus{Badge: string(x), Class: "staged", Title: noun + " — staged for commit"}
	}
	return gitFileStatus{}
}

// entryStatus resolves the annotation for one listing entry: a whole-dir
// state if the listing itself is untracked/ignored, the entry's own state,
// or (for subdirectories) the summary of changes within.
func (ws *worktreeStatus) entryStatus(name string, isDir bool) gitFileStatus {
	if ws.all.Badge != "" {
		return ws.all
	}
	if st, ok := ws.files[name]; ok {
		return st
	}
	if isDir {
		if c := ws.dirs[name]; c != nil && c.any() {
			return c.badge()
		}
	}
	return gitFileStatus{}
}

// statusLine builds a listing's "git:" summary. The worktree root gets
// the full line — branch, sync against the upstream as of the last fetch,
// and dirty counts (or "clean"). Deeper listings get just the counts,
// scoped to their own subtree, and only when something is dirty there.
func (ws *worktreeStatus) statusLine() []gitStatusItem {
	if !ws.isRoot {
		var items []gitStatusItem
		for _, f := range ws.counts.facts() {
			items = append(items, gitStatusItem{Text: f, Bad: true})
		}
		return items
	}
	var items []gitStatusItem
	switch {
	case ws.branch == "(detached)" && ws.oid != "":
		items = append(items, gitStatusItem{Text: "detached HEAD at " + ws.oid})
	case ws.branch != "":
		items = append(items, gitStatusItem{Text: "branch " + ws.branch})
	}
	switch {
	case ws.hasAB && ws.ahead == 0 && ws.behind == 0:
		items = append(items, gitStatusItem{Text: "in sync with " + ws.upstream})
	case ws.hasAB:
		var sync []string
		if ws.ahead > 0 {
			sync = append(sync, fmt.Sprintf("ahead %d", ws.ahead))
		}
		if ws.behind > 0 {
			sync = append(sync, fmt.Sprintf("behind %d", ws.behind))
		}
		items = append(items, gitStatusItem{Text: strings.Join(sync, ", ") + " of " + ws.upstream, Bad: true})
	default:
		items = append(items, gitStatusItem{Text: "no upstream"})
	}
	if ws.counts.any() {
		for _, f := range ws.counts.facts() {
			items = append(items, gitStatusItem{Text: f, Bad: true})
		}
	} else {
		items = append(items, gitStatusItem{Text: "clean"})
	}
	return items
}

// Sort keys accepted in the ?sort= query parameter.
const (
	sortTime = "time"
	sortName = "name"
	sortSize = "size"
)

// normalizeSort maps ?sort= and ?dir= query values to a sort key and
// direction. Each key has a natural default direction: time newest-first,
// size largest-first, name A-Z. "newest" is accepted as a legacy alias.
func normalizeSort(q url.Values) (key string, desc bool) {
	switch q.Get("sort") {
	case sortName:
		key = sortName
	case sortSize:
		key = sortSize
	default:
		key = sortTime
	}
	switch q.Get("dir") {
	case "asc":
		desc = false
	case "desc":
		desc = true
	default:
		desc = key != sortName
	}
	return key, desc
}

type sortLink struct {
	Label  string
	Href   string
	Active bool
	Arrow  string
}

// sortLinks builds the sort selector: clicking the active key reverses its
// direction, clicking any other switches to it in its natural direction.
func sortLinks(key string, desc bool) []sortLink {
	dir := func(d bool) string {
		if d {
			return "desc"
		}
		return "asc"
	}
	mk := func(k string, defDesc bool) sortLink {
		l := sortLink{Label: k}
		if k == key {
			l.Active = true
			l.Arrow = "▴" // ▴ ascending
			if desc {
				l.Arrow = "▾" // ▾ descending
			}
			l.Href = "?sort=" + k + "&dir=" + dir(!desc)
		} else {
			l.Href = "?sort=" + k + "&dir=" + dir(defDesc)
		}
		return l
	}
	return []sortLink{mk(sortTime, true), mk(sortName, false), mk(sortSize, true)}
}

// dirItem pairs a directory entry with its FileInfo (nil when Stat failed) so
// sorting and rendering don't repeat the lookup.
type dirItem struct {
	entry fs.DirEntry
	info  fs.FileInfo
}

// sortDirItems orders a listing. Directories always come first; within that,
// the requested key and direction apply (with markdown grouped before other
// files under name sort — the original reading order). Name breaks all
// remaining ties, ascending and case-insensitively.
func sortDirItems(items []dirItem, key string, desc bool) {
	rank := func(it dirItem) int {
		switch {
		case it.entry.IsDir():
			return 0
		case key == sortName && strings.EqualFold(path.Ext(it.entry.Name()), ".md"):
			return 1
		default:
			return 2
		}
	}
	modTime := func(it dirItem) time.Time {
		if it.info == nil {
			return time.Time{}
		}
		return it.info.ModTime()
	}
	compare := func(a, b dirItem) int {
		switch key {
		case sortName:
			return strings.Compare(strings.ToLower(a.entry.Name()), strings.ToLower(b.entry.Name()))
		case sortSize:
			if a.entry.IsDir() || a.info == nil || b.info == nil {
				return 0
			}
			switch {
			case a.info.Size() < b.info.Size():
				return -1
			case a.info.Size() > b.info.Size():
				return 1
			}
			return 0
		default: // sortTime
			ta, tb := modTime(a), modTime(b)
			switch {
			case ta.Before(tb):
				return -1
			case tb.Before(ta):
				return 1
			}
			return 0
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		c := compare(a, b)
		if desc {
			c = -c
		}
		if c != 0 {
			return c < 0
		}
		return strings.ToLower(a.entry.Name()) < strings.ToLower(b.entry.Name())
	})
}

// maxBlurbBytes caps the size of a blurb.txt shown in directory listings;
// larger (or non-text) files are simply not inlined.
const maxBlurbBytes = 512

// The files that describe a directory, each in order of preference. Like
// README, they match regardless of capitalization.
var (
	blurbNames  = []string{"blurb.txt", "blurb.md"}
	aboutNames  = []string{"about.md", "about.txt"}
	readmeNames = []string{"README.md", "README.txt"}
)

// readBlurb returns the trimmed contents of the blurb directly inside dir
// (blurb.txt, or else blurb.md, shown as plain text), or "" when there is
// none or it is too large or not plain text. entries, when the caller has
// already listed dir, finds the blurb in any capitalization. Without them —
// a child's row in its parent's listing, where listing every child would be
// costly — each name is tried directly, which ignores case only on
// case-insensitive filesystems (the macOS default).
func (s fileServer) readBlurb(dir string, entries []fs.DirEntry) string {
	var blurbPath string
	if entries != nil {
		if found := findNamed(entries, blurbNames); found != "" {
			blurbPath = path.Join(dir, found)
		}
	} else {
		for _, name := range blurbNames {
			if info, err := fs.Stat(s.fsys, path.Join(dir, name)); err == nil && !info.IsDir() {
				blurbPath = path.Join(dir, name)
				break
			}
		}
	}
	if blurbPath == "" {
		return ""
	}
	info, err := fs.Stat(s.fsys, blurbPath)
	if err != nil || info.IsDir() || info.Size() > maxBlurbBytes {
		return ""
	}
	text, err := fs.ReadFile(s.fsys, blurbPath)
	if err != nil || !isPlainText(text) {
		return ""
	}
	return strings.TrimSpace(string(text))
}

// isPlainText reports whether b is valid UTF-8 free of control characters
// other than ordinary whitespace.
func isPlainText(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, r := range string(b) {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}

// previewMarkdown renders the Markdown file full as a body fragment for
// embedding in a listing, or returns "" when it is too large, pandoc fails,
// or no heavy-work slot is free. A preview is decoration: it is skipped
// rather than queued behind heavy work.
func (s fileServer) previewMarkdown(ctx context.Context, full string) template.HTML {
	// The same size gate as serveDocument: an oversized file just doesn't
	// preview (as with a pandoc failure).
	if info, err := fs.Stat(s.fsys, full); err != nil || info.Size() > maxDocumentBytes {
		return ""
	}
	release, ok := tryAcquireHeavy()
	if !ok {
		return ""
	}
	html, err := s.renderDocument(ctx, full, renderOptions{})
	release()
	if err != nil {
		log.Printf("pandoc failed for %s: %v", full, err)
		return ""
	}
	return template.HTML(html)
}

// previewText reads the plain-text file full for inline display in a
// listing, subject to the same size gate as serveDocument.
func (s fileServer) previewText(full string) (string, bool) {
	if info, err := fs.Stat(s.fsys, full); err != nil || info.Size() > maxDocumentBytes {
		return "", false
	}
	text, err := fs.ReadFile(s.fsys, full)
	if err != nil {
		log.Printf("read %s: %v", full, err)
		return "", false
	}
	return string(text), true
}

// findNamed returns the name, as cased on disk, of the first file among
// entries matching one of wants (tried in order), ignoring case.
func findNamed(entries []fs.DirEntry, wants []string) string {
	for _, want := range wants {
		for _, entry := range entries {
			if !entry.IsDir() && strings.EqualFold(entry.Name(), want) {
				return entry.Name()
			}
		}
	}
	return ""
}

// displayPath is name as seen from the serve root, including any enclosing
// zip archives ("." at the root itself).
func (s fileServer) displayPath(name string) string {
	return path.Join(strings.TrimPrefix(s.base, "/"), name)
}

func (s fileServer) breadcrumbs(name string) []crumb {
	crumbs := []crumb{{Name: "/", Href: "/"}}
	full := s.displayPath(name)
	if full == "." || full == "" {
		return crumbs
	}

	href := "/"
	for _, seg := range strings.Split(full, "/") {
		href += (&url.URL{Path: seg}).String() + "/"
		crumbs = append(crumbs, crumb{Name: seg, Href: href})
	}
	return crumbs
}

// listingSummary formats the headline atop directory and archive listings:
// "5 dirs · 23 files · 1.4 GB". The byte total covers the listed files
// only (dot-files and subdirectory contents excluded).
func listingSummary(dirs, files int, size int64) string {
	summary := fmt.Sprintf("%d dir%s · %d file%s", dirs, plural(dirs), files, plural(files))
	if size > 0 {
		summary += " · " + humanSize(size)
	}
	return summary
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

type directoryPage struct {
	Title      string
	InboxHref  string
	Crumbs     []crumb
	Blurb      string
	AboutName  string        // about.md or about.txt as named on disk, titling its section
	About      template.HTML // rendered about.md, shown beneath the blurb
	AboutText  string        // about.txt contents, when there is no about.md
	Summary    string
	SortLinks  []sortLink
	RawHref    string
	QueryForm  bool
	Query      string
	QueryHint  string // example table name for the query box placeholder
	QueryError string
	QuerySheet *sheetView
	StatsAsync bool
	Entries    []dirEntryView
	Dotted     []dirEntryView
	ReadmeName string
	Readme     template.HTML
	ReadmeText string
	Git        *gitView
	GitLine    []gitStatusItem
}

type crumb struct {
	Name string
	Href string
}

type dirEntryView struct {
	Name    string
	Href    string
	IsDir   bool
	Blurb   string
	Size    string
	ModTime string
	Git     gitFileStatus
	Ghost   bool // git knows the name but the file is gone from disk (deleted)
}

// freshBackJS reloads a page restored from the browser's back/forward
// cache, which would otherwise resurrect it as frozen at navigation time —
// stale git annotations and listings included — bypassing the no-store
// headers (bfcache ignores them). persisted is true only for such
// restores, so normal loads never double-fetch and there is no loop. The
// media player pages skip this: bfcache is what preserves their playback
// state across Back.
const freshBackJS = `<script>
addEventListener("pageshow", function (e) {
  if (e.persisted) location.reload();
});
</script>
`

// dropJS lets any rendered page accept a drag-and-dropped file or folder: a
// file is uploaded to the drop endpoint (with a floating progress monitor,
// since large files take a while) and the browser navigates to the stored
// copy, which renders through the ordinary pipeline like any other file; a
// folder is never uploaded — the cd endpoint locates it on disk and the
// browser navigates to its listing.

var dropJS = `<script>
(function () {
  // The Mac app receives original file URLs through native Finder drops.
  if (location.protocol === "fb:") return;
  var maxDrop = ` + strconv.Itoa(maxDropBytes) + `;
  var maxChildren = ` + strconv.Itoa(maxCdChildren) + `;
  var box, msg, bar;

  function human(n) {
    var units = ["B", "KB", "MB", "GB"], i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    return (i ? n.toFixed(1) : n) + " " + units[i];
  }

  function panel() {
    if (box) return;
    box = document.createElement("div");
    box.style.cssText = "position:fixed;left:50%;bottom:2rem;transform:translateX(-50%);" +
      "background:#1f2328;color:#fff;padding:0.6rem 1rem;border-radius:8px;" +
      "font:0.85rem -apple-system,BlinkMacSystemFont,sans-serif;box-shadow:0 4px 12px rgba(0,0,0,0.35);" +
      "z-index:9999;min-width:18rem;max-width:80vw";
    msg = document.createElement("div");
    msg.style.cssText = "overflow:hidden;text-overflow:ellipsis;white-space:nowrap";
    bar = document.createElement("div");
    bar.style.cssText = "height:4px;background:#2b8aff;border-radius:2px;margin-top:0.45rem;width:0%";
    box.appendChild(msg);
    box.appendChild(bar);
    box.onclick = hide;
    document.body.appendChild(box);
  }

  function show(text, frac) {
    panel();
    box.style.display = "block";
    bar.style.background = "#2b8aff";
    msg.textContent = text;
    bar.style.width = (frac == null ? 0 : Math.round(frac * 100)) + "%";
  }

  function fail(text) {
    show(text, 1);
    bar.style.background = "#f85149";
    setTimeout(hide, 8000);
  }

  function hide() { if (box) box.style.display = "none"; }

  // A dropped folder is not uploaded: it already lives on the machine this
  // server browses. Whatever the browser reveals about it — a file:// URI
  // (Safari), or just its name and child names (Chrome, Firefox) — goes to
  // the cd endpoint, which finds the folder on disk and replies with its
  // listing URL. The URIs and File must be captured synchronously here;
  // the dataTransfer goes inert once the drop handler returns.
  function cd(dt, entry) {
    var uris = [];
    try {
      (dt.getData("text/uri-list") || "").split(/\r?\n/).forEach(function (line) {
        if (line && line[0] !== "#") uris.push(line);
      });
    } catch (err) {}
    try {
      var pub = dt.getData("public.file-url");
      if (pub && uris.indexOf(pub) < 0) uris.push(pub);
    } catch (err) {}
    var modified = dt.files && dt.files[0] ? dt.files[0].lastModified || 0 : 0;

    show("locating " + entry.name + " …", null);
    var children = [], reader = entry.createReader();
    (function readMore() {
      reader.readEntries(function (batch) {
        for (var i = 0; i < batch.length; i++) children.push(batch[i].name);
        if (batch.length && children.length < maxChildren) { readMore(); return; }
        locate();
      }, locate);
    })();

    function locate() {
      var xhr = new XMLHttpRequest();
      xhr.open("POST", "/` + assetPrefix + `/cd");
      xhr.onload = function () {
        if (xhr.status === 200) {
          show("opening " + entry.name + " …", 1);
          location.href = xhr.responseText;
        } else {
          fail((xhr.responseText || xhr.status + " " + xhr.statusText).trim());
        }
      };
      xhr.onerror = function () { fail(entry.name + ": lookup failed"); };
      xhr.send(JSON.stringify({
        name: entry.name,
        uris: uris,
        children: children.slice(0, maxChildren),
        modified: modified
      }));
    }
  }

  addEventListener("dragover", function (e) { e.preventDefault(); });
  addEventListener("drop", function (e) {
    e.preventDefault();
    var dt = e.dataTransfer;
    if (!dt) return;
    var item = dt.items && dt.items[0];
    var entry = item && item.webkitGetAsEntry && item.webkitGetAsEntry();
    if (entry && entry.isDirectory) { cd(dt, entry); return; }
    var f = dt.files && dt.files[0];
    if (!f) return;
    if (f.size > maxDrop) {
      fail(f.name + " is too large: " + human(f.size) + " (limit " + human(maxDrop) + ")");
      return;
    }

    var xhr = new XMLHttpRequest();
    xhr.open("POST", "/` + assetPrefix + `/drop?name=" + encodeURIComponent(f.name));
    xhr.upload.onprogress = function (ev) {
      if (ev.lengthComputable) {
        show("uploading " + f.name + " — " + human(ev.loaded) + " of " + human(ev.total), ev.loaded / ev.total);
      }
    };
    xhr.onload = function () {
      if (xhr.status === 200) {
        show("opening " + f.name + " …", 1);
        location.href = xhr.responseText;
      } else {
        fail(f.name + ": " + (xhr.responseText || xhr.status + " " + xhr.statusText).trim());
      }
    };
    xhr.onerror = function () { fail(f.name + ": upload failed"); };
    show("uploading " + f.name + " …", 0);
    xhr.send(f);
  });
})();
</script>
`

// dataTableDefine is the shared "datatable" sub-template rendering one
// sheetView as a coordinate-framed table; parsed into both the directory
// template (for query results) and the table template.
const dataTableDefine = `{{define "datatable"}}{{if .Name}}<h2 class="sheet">{{.Name}}</h2>
{{end}}{{if .Summary}}<p class="summary">{{.Summary}}</p>
{{end}}{{if or .Header .Rows}}<div class="tablewrap">
<table class="data">
<tr class="coords"><td class="rownum"></td>{{range .ColNums}}<td class="colnum">{{.}}</td>{{end}}</tr>
{{if .Header}}<tr><th class="corner"></th>{{range .Header}}<th>{{.}}</th>{{end}}</tr>
{{end}}{{range .Rows}}<tr><td class="rownum">{{.N}}</td>{{range .Cells}}<td>{{if .Link}}<a href="{{.Link}}" target="_blank" rel="noopener">{{.Text}}</a>{{else}}{{.Text}}{{end}}{{if .More}}<a class="more" href="{{.More}}">&hellip;&nbsp;more</a>{{end}}</td>{{end}}</tr>
{{end}}</table>
</div>
{{else}}<p class="summary">(empty)</p>
{{end}}{{if .Omitted}}<p class="summary">&hellip; and {{.Omitted}} more rows</p>
{{end}}{{end}}
`

// cellFocusJS scrolls the table cell named by a #cell=row,col fragment into
// view and flashes it, so "back to table" from a full-cell page returns to
// the spot the reader left rather than the top-left corner. Shared by the
// directory and table templates; runs at the end of body.
const cellFocusJS = `<script>
(function () {
  var m = /^#cell=(\d+),(\d+)$/.exec(location.hash);
  if (!m) return;
  var table = document.querySelector("table.data");
  if (!table) return;
  var tr = table.rows[+m[1] + 1]; // rows 0 and 1 are the coords and header
  var td = tr && tr.cells[+m[2]]; // cell 0 is the row number
  if (!td) return;
  td.scrollIntoView({ block: "center", inline: "center" });
  td.style.outline = "2px solid #0969da";
  td.style.outlineOffset = "-2px";
  setTimeout(function () { td.style.outline = ""; }, 2000);
})();
</script>
`

// dataTableCSS styles the coordinate-framed data tables plus the sqlite
// query form; shared by the directory and table templates.
const dataTableCSS = `  p.summary { color: #57606a; font-size: 0.85rem; }
  h2.sheet { font-size: 1rem; margin: 1.5rem 0 0.4rem; }
  div.tablewrap {
    overflow: auto;
    max-height: 85vh;
    width: fit-content;  /* hug narrow tables instead of spanning the page */
    max-width: 100%;
    border: 1px solid #d0d7de;
  }
  /* Sticky cells need border-collapse: separate — collapsed borders stay
     behind when a cell is stuck — and opaque backgrounds to cover the data
     scrolling beneath them. */
  table.data {
    border-collapse: separate;
    border-spacing: 0;
    font-size: 0.85rem;
    font-variant-numeric: tabular-nums;
  }
  table.data th, table.data td {
    border-right: 1px solid #d0d7de;
    border-bottom: 1px solid #d0d7de;
    padding: 0.3rem 0.6rem;
    text-align: left;
    vertical-align: top;
    background-color: #fff;
  }
  table.data th {
    position: sticky;
    top: 2rem;                /* pinned just below the coords row */
    z-index: 2;
    white-space: nowrap;
    background-color: #f6f8fa;
    font-weight: 600;
  }
  table.data td.rownum, table.data td.colnum, table.data th.corner {
    background-color: #e7f0fa;  /* faint blue sets coordinates apart from data */
    color: #57606a;
    text-align: center;
  }
  table.data tr.coords td {
    position: sticky;
    top: 0;
    z-index: 2;
    height: 2rem;             /* fixed so the header row can pin right below */
    box-sizing: border-box;
  }
  table.data td.rownum { position: sticky; left: 0; z-index: 1; }
  table.data th.corner { left: 0; z-index: 3; }
  table.data tr.coords td.rownum { left: 0; z-index: 3; }
  table.data a.more { white-space: nowrap; }
  div.schema { margin-top: 0.5rem; font-size: 0.85rem; overflow-x: auto; }
  form.query { margin: 0 0 1rem; }
  form.query input {
    width: min(48em, 100%);
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    padding: 0.35rem 0.5rem;
    border: 1px solid #d0d7de;
    border-radius: 6px;
    box-sizing: border-box;
  }
  p.queryerror {
    color: #cf222e;
    font-size: 0.85rem;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  }
`

var directoryTemplate = template.Must(template.New("directory").Parse(browserBreadcrumbsDefine + dataTableDefine + `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: light; }
  html { color: #1a1a1a; background-color: #fdfdfd; }
  body {
    margin: 0 auto;
    max-width: 56em;  /* wider than content pages: listings carry name, blurb, and metadata columns */
    padding: 50px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
  }
  @media (max-width: 600px) { body { padding: 12px; } }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  /* The blurb and about.md describe the folder in its author's words, so
     they read in full-contrast black rather than the muted chrome gray. */
  p.blurb { margin: -0.5rem 0 1rem; color: #000; }
  /* about.md: an introduction between the blurb and the listing, titled
     like the README section, with headings kept small so it doesn't
     outshout the page. */
  section.about { margin: 0 0 1.25rem; border-top: 1px solid #d0d7de; }
  section.about h1.about-title { font-size: 1rem; color: #57606a; font-weight: 600; margin: 0.6rem 0; }
  div.about-body { color: #000; line-height: 1.5; }
  div.about-body > :first-child { margin-top: 0; }
  div.about-body > :last-child { margin-bottom: 0; }
  div.about-body p, div.about-body ul, div.about-body ol { margin: 0 0 0.6rem; }
  div.about-body h1 { font-size: 1.25rem; margin: 1rem 0 0.5rem; }
  div.about-body h2 { font-size: 1.1rem; margin: 1rem 0 0.5rem; }
  div.about-body h3, div.about-body h4 { font-size: 1rem; margin: 0.8rem 0 0.4rem; }
  div.about-body img { max-width: 100%; }
  div.about-body pre { overflow-x: auto; }
  /* about.txt keeps its line breaks but reads in the page's own font. */
  div.about-body p.about-text { white-space: pre-wrap; }
  div.sort { margin-bottom: 0.5rem; font-size: 0.85rem; color: #57606a; }
  div.sort a.active { font-weight: 600; color: #1a1a1a; }
  nav a.raw { float: right; font-weight: 400; font-size: 0.85rem; }
  details.dotfiles { margin-top: 1rem; }
  details.dotfiles summary {
    cursor: pointer;
    color: #57606a;
    font-size: 0.85rem;
    margin-bottom: 0.3rem;
  }
  table.listing { border-collapse: collapse; width: 100%; }
  table.listing td { padding: 0.3rem 0.5rem 0.3rem 0; }
  /* Directory rows use separate name and blurb cells; file rows (which never
     have blurbs) span both with colspan=2, so a long filename neither widens
     the directory-name column nor leaves an empty blurb gap. Caps live on the
     anchors, not the cells: a max-width on a td makes its column reserve the
     cap width even when every name is short. */
  table.listing td.dname { white-space: nowrap; width: 1%; }
  table.listing td.dname a,
  table.listing td.fname a {
    display: inline-block;
    max-width: 24em;
    overflow: hidden;
    text-overflow: ellipsis;
    vertical-align: bottom;
  }
  table.listing td.fname { white-space: nowrap; }
  /* Let filenames use the combined name+blurb region, but never force the
     table wider than the window: cap against the viewport with room for the
     size/date columns. */
  table.listing td.fname a { max-width: min(42em, calc(100vw - 26em)); }
  /* width 100% + max-width 0 makes the blurb cell absorb exactly the spare
     table width (names and dates shrink to content via width 1%), truncating
     with an ellipsis at whatever space is actually available. */
  table.listing td.blurb {
    color: #57606a;
    font-size: 0.85rem;
    width: 100%;
    max-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    padding-left: 1rem;
  }
  /* On narrow windows, tighten the name caps; blurbs shrink on their own. */
  @media (max-width: 48em) {
    table.listing td.dname a, table.listing td.fname a { max-width: 14em; }
  }
  table.listing td.meta {
    color: #57606a;
    font-size: 0.85rem;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
    width: 1%;
  }
  /* Git worktree annotations: small colored badges after names, hover
     titles carry the words; ignored files fade instead of badging. */
  span.gitb {
    margin-left: 0.5em;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.7rem;
    font-weight: 600;
    cursor: default;
  }
  span.gitb.modified { color: #9a6700; }
  span.gitb.staged { color: #1a7f37; }
  span.gitb.untracked { color: #6e7781; }
  span.gitb.conflict { color: #cf222e; }
  span.gitb.ignored { color: #8c959f; font-weight: 400; }
  span.gitghost { color: #8c959f; text-decoration: line-through; cursor: default; }
  p.gitline { margin: -0.3rem 0 0.6rem; font-size: 0.85rem; color: #57606a; }
  p.gitline span.bad { color: #9a6700; font-weight: 600; }
  section.readme { margin-top: 2rem; border-top: 1px solid #d0d7de; }
  section.readme img { max-width: 100%; }
  section.readme h1.readme-title { font-size: 1rem; color: #57606a; font-weight: 600; }
  section.readme pre.readme-text {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
    white-space: pre-wrap;
  }
  section.git { margin-top: 2rem; border-top: 1px solid #d0d7de; }
  section.git h1.git-title { font-size: 1rem; color: #57606a; font-weight: 600; }
  section.git p { margin: 0.3rem 0; font-size: 0.85rem; color: #57606a; }
  table.commits { border-collapse: collapse; font-size: 0.85rem; margin-top: 0.75rem; }
  table.commits td { padding: 0.25rem 1rem 0.25rem 0; vertical-align: baseline; }
  table.commits td.hash {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    color: #57606a;
    white-space: nowrap;
  }
  table.commits td.cmeta {
    color: #57606a;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }
` + browserBreadcrumbsCSS + dataTableCSS + `</style>
` + dropJS + freshBackJS + `</head>
<body>
<nav class="breadcrumbs" aria-label="Path">{{template "breadcrumbs" .Crumbs}}{{if .RawHref}}<a class="raw" href="{{.RawHref}}">raw</a>{{end}}</nav>
{{if .InboxHref}}<p><a href="{{.InboxHref}}">Email inbox view</a></p>{{end}}
{{if .Blurb}}<p class="blurb">{{.Blurb}}</p>
{{end}}{{if .AboutName}}<section class="about">
<h1 class="about-title">{{.AboutName}}</h1>
<div class="about-body">
{{if .About}}{{.About}}{{else}}<p class="about-text">{{.AboutText}}</p>{{end}}
</div>
</section>
{{end}}{{if .Summary}}<p class="summary" id="listsum">{{.Summary}}</p>
{{end}}{{with .GitLine}}<p class="gitline">git: {{range $i, $it := .}}{{if $i}}<span class="sep"> &middot; </span>{{end}}<span{{if $it.Bad}} class="bad"{{end}}>{{$it.Text}}</span>{{end}}</p>
{{end}}{{if .QueryForm}}<form class="query" method="get" action="">
<input type="text" name="q" value="{{.Query}}" placeholder="SQL query, e.g. select * from {{if .QueryHint}}{{.QueryHint}}{{else}}some_table{{end}} limit 10" spellcheck="false" autocomplete="off">
</form>
{{with .QueryError}}<p class="queryerror">{{.}}</p>
{{end}}{{with .QuerySheet}}{{template "datatable" .}}
{{end}}{{end}}{{if .StatsAsync}}<p class="summary" id="statprog"></p>
{{end}}{{if .SortLinks}}<div class="sort">sort: {{range $i, $l := .SortLinks}}{{if $i}} &middot; {{end}}<a {{if $l.Active}}class="active" {{end}}href="{{$l.Href}}">{{$l.Label}}{{if $l.Active}} {{$l.Arrow}}{{end}}</a>{{end}}</div>
{{end}}
{{define "ename"}}{{if .Ghost}}<span class="gitghost" title="{{.Name}} — {{.Git.Title}}">{{.Name}}</span>{{else}}<a href="{{.Href}}" title="{{.Name}}">{{.Name}}</a>{{end}}{{with .Git}}{{if .Badge}}<span class="gitb {{.Class}}" title="{{.Title}}">{{.Badge}}</span>{{end}}{{end}}{{end}}{{define "rows"}}{{range .}}<tr data-name="{{.Name}}">{{if .IsDir}}<td class="dname">{{template "ename" .}}</td><td class="blurb"{{with .Blurb}} title="{{.}}"{{end}}>{{.Blurb}}</td>{{else}}<td class="fname" colspan="2">{{template "ename" .}}</td>{{end}}<td class="meta">{{.Size}}</td><td class="meta">{{.ModTime}}</td></tr>
{{end}}{{end}}<table class="listing">
{{template "rows" .Entries}}</table>
{{if .Dotted}}<details class="dotfiles">
<summary>{{len .Dotted}} dot-file{{if ne (len .Dotted) 1}}s{{end}}</summary>
<table class="listing">
{{template "rows" .Dotted}}</table>
</details>{{end}}
{{if .ReadmeName}}<section class="readme">
<h1 class="readme-title">{{.ReadmeName}}</h1>
{{if .Readme}}{{.Readme}}{{else}}<pre class="readme-text">{{.ReadmeText}}</pre>{{end}}
</section>{{end}}
{{with .Git}}<section class="git">
<h1 class="git-title">git repository</h1>
<p>{{.Head}}{{range .Facts}} &middot; {{.}}{{end}}</p>
{{range .Remotes}}<p>{{.}}</p>
{{end}}{{if .Commits}}<table class="commits">
{{range .Commits}}<tr><td class="hash">{{.Hash}}</td><td class="cmeta">{{.Date}}</td><td class="cmeta">{{.Author}}</td><td>{{.Subject}}</td></tr>
{{end}}</table>{{end}}
</section>{{end}}
{{if .StatsAsync}}` + statsJS + `{{end}}` + cellFocusJS + pageFooter + `</body>
</html>
`))

// statsJS fills in per-table stats on sqlite listing pages one table at a
// time, with a progress indicator, so listings of huge databases render
// instantly instead of waiting on every COUNT(*). As it goes it totals rows
// and bytes, and appends them to the summary line when the sweep finishes.
const statsJS = `<script>
(function () {
  var prog = document.getElementById("statprog");
  var sum = document.getElementById("listsum");
  var rows = Array.prototype.slice.call(document.querySelectorAll("table.listing tr[data-name]"))
    .filter(function (tr) { return tr.getAttribute("data-name") !== ".."; });
  if (!rows.length) { if (prog) prog.remove(); return; }
  var totalRows = 0, totalBytes = 0;
  function human(n) {
    var units = ["B", "KB", "MB", "GB", "TB"], i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    return (i ? n.toFixed(1) : n) + " " + units[i];
  }
  function finish() {
    prog.remove();
    if (!sum) return;
    sum.textContent += " · " + totalRows + (totalRows === 1 ? " row" : " rows");
    if (totalBytes > 0) sum.textContent += " · " + human(totalBytes);
  }
  function next(i) {
    if (i >= rows.length) { finish(); return; }
    var name = rows[i].getAttribute("data-name");
    var pct = Math.round(100 * i / rows.length);
    prog.textContent = "computing table stats — " + (i + 1) + " of " + rows.length + ": " + name + " …";
    prog.style.background = "linear-gradient(to right, #e7f0fa " + pct + "%, transparent " + pct + "%)";
    fetch(location.pathname + "?stat=" + encodeURIComponent(name))
      .then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); })
      .then(function (st) {
        var metas = rows[i].querySelectorAll("td.meta");
        if (metas[0]) metas[0].textContent = st.detail;
        if (metas[1]) metas[1].textContent = st.bytes;
        totalRows += st.rows || 0;
        totalBytes += st.size || 0;
      })
      .catch(function () {})
      .then(function () { next(i + 1); });
  }
  next(0);
})();
</script>
`

var pandocHeader = `<link rel="icon" href="/` + assetPrefix + `/favicon.png">
<script>
  MathJax = {
    chtml: { fontURL: "/` + assetPrefix + `/mathjax/output/chtml/fonts/woff-v2" }
  };
</script>
` + pandocStyle + dropJS + freshBackJS

const pandocStyle = `<style>
  :root {
    color-scheme: light;
  }

  blockquote {
    color: #000;
    border-left: 0.2rem solid #222;
    margin-left: 0;
    padding-left: 1rem;
  }

  @media print {
    /* Let the print settings control margins consistently on every page. */
    @page {
      @bottom-center {
        content: counter(page) " / " counter(pages);
        color: #000 !important;
        -webkit-text-fill-color: #000 !important;
        font-size: 11pt;
      }
    }

    body {
      margin: 0;
      max-width: none;
      padding: 0;
    }

    pre {
      white-space: pre-wrap;
      overflow: visible;
    }

    pre code {
      white-space: inherit;
      overflow-wrap: anywhere;
    }

    table {
      display: table;
      max-width: 100%;
      overflow: visible;
    }

    thead { display: table-header-group; }
    h1, h2, h3, h4, h5, h6 { break-after: avoid; }

    html,
    body,
    body * {
      color: #000 !important;
      -webkit-text-fill-color: #000 !important;
      opacity: 1 !important;
      text-shadow: none !important;
    }
  }
</style>
`
