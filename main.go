package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/pkg/browser"

	"github.com/hymkor/struct2flag"
)

var jumpTable = map[string]func(h *Handler, w http.ResponseWriter, req *http.Request) error{
	"Edit":       (*Handler).actionEdit,
	"Save":       (*Handler).actionSave,
	"New":        (*Handler).actionNew,
	"Cancel":     (*Handler).actionCancel,
	"RawPreview": (*Handler).actionRawPreview,
	"Shutdown":   (*Handler).actionShutdown,
	"Sleep":      (*Handler).actionSleep,
}

func (handler *Handler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	log.Printf("%s %s \"%s\"\n", req.RemoteAddr, req.Method, req.URL.Path)

	err := handler.serveHTTP(w, req)
	if err != nil {
		log.Println(err.Error())
		if os.IsNotExist(err) {
			http.NotFound(w, req)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
}

func (h *Handler) serveHTTP(w http.ResponseWriter, req *http.Request) error {
	if f, ok := jumpTable[req.FormValue("a")]; ok {
		return f(h, w, req)
	}
	stat, err := h.Stat(req.URL.Path)
	if err != nil {
		return err
	}
	if stat.IsDir() {
		return h.listIndex(w, req)
	} else if ext := path.Ext(req.URL.Path); strings.EqualFold(ext, ".md") || strings.EqualFold(ext, ".mkd") {
		return h.serveMarkdown(w, req)
	} else {
		return h.serveFile(w, req)
	}
}

func (h *Handler) serveFile(w http.ResponseWriter, req *http.Request) error {
	http.ServeFileFS(w, req, h.root.FS(), req.URL.Path)
	return nil
}

func (h *Handler) listIndex(w http.ResponseWriter, req *http.Request) error {
	if !strings.HasSuffix(req.URL.Path, "/") {
		http.Redirect(w, req, req.URL.Path+"/", http.StatusMovedPermanently)
		return nil
	}
	all := req.URL.Query().Has("all")
	files, err := h.ReadDir(req.URL.Path)
	if err != nil {
		return err
	}
	showOK(w)
	fmt.Fprintf(w, htmlHeader1, gitHubCss)
	dir_ := html.EscapeString(req.URL.Path)
	io.WriteString(w, "<h1>Index: ")
	printNestPath(w, req.URL.Path)
	io.WriteString(w, "</h1><p>\n")
	if all {
		fmt.Fprintf(w, "( <a href=\"%s\">Markdown Only</a> / <strong>All</strong> )\n", req.URL.Path)
	} else {
		fmt.Fprintf(w, "( <strong>Markdown Only</strong> / <a href=\"%s?all\">All</a> )\n", req.URL.Path)
	}
	io.WriteString(w, "</p><ul>\n")
	for _, entry := range files {
		name := entry.Name()
		if !all && !entry.IsDir() {
			if name[0] == '.' {
				continue
			}
			if !strings.EqualFold(path.Ext(name), ".md") {
				continue
			}
		}
		slash := ""
		if entry.IsDir() {
			slash = "/"
		}
		fmt.Fprintf(w, "<li><a href=\"%s%s\">%s%s",
			url.PathEscape(name),
			slash,
			html.EscapeString(name),
			slash)
		io.WriteString(w, "</a></li>\n")
	}
	io.WriteString(w, "</ul>\n")
	fmt.Fprintf(w, "<form action=\"%s\" method=\"POST\">\n", dir_)
	fmt.Fprintf(w, "<input type=\"hidden\" name=\"dir\" value=\"%s\" />\n", dir_)
	io.WriteString(w, "<input type=\"text\" name=\"p\" /><tt>.md</tt>\n")
	io.WriteString(w, "<input type=\"submit\" name=\"a\" value=\"New\" />\n")
	io.WriteString(w, "</form>\n")
	io.WriteString(w, "<a href=\"?a=Shutdown\">Shutdown Service</a>\n")
	fmt.Fprintln(w, htmlFooter)
	return nil
}

func (h *Handler) actionShutdown(w http.ResponseWriter, req *http.Request) error {
	showOK(w)
	io.WriteString(w, "<html><body>Stopping web server...</body></html>")
	h.cancel()
	return nil
}

func (h *Handler) actionSleep(w http.ResponseWriter, req *http.Request) error {
	showOK(w)
	io.WriteString(w, "<html><body>Sleeping 100 seconds</body></html>")
	log.Print("Sleeping 100 seconds")
	time.Sleep(100 * time.Second)
	return nil
}

const timeoutSeconds = 5

func handleCtrlC(ctx context.Context, service *http.Server) (
	context.Context, context.CancelFunc) {

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)

	go func() {
		<-ctx.Done()
		stop()
		_ctx, _cancel := context.WithTimeout(
			context.Background(),
			timeoutSeconds*time.Second)
		defer _cancel()

		if err := service.Shutdown(_ctx); err != nil {
			log.Printf("Shutdown: %v", err)
		}
	}()
	return ctx, stop
}

type Config struct {
	WorkDir  string `flag:"C,Change working directory"`
	Port     uint   `flag:"P,Port number"`
	Start    bool   `flag:"start,Open web browser at startup"`
	Unsafe   bool   `flag:"unsafe,Render raw HTML or potentially dangerous links"`
	HardWrap bool   `flag:"hardwrap,Render newlines as <br>."`
}

func New() *Config {
	return &Config{
		Port: 8000,
	}
}

func (cfg Config) Run() error {
	if cfg.WorkDir != "" {
		if err := os.Chdir(cfg.WorkDir); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		return err
	}
	if cfg.Start {
		url := "http://" + listener.Addr().String() + "/"
		go func() {
			if err := browser.OpenURL(url); err != nil {
				log.Printf("cannot open browser: %v", err)
			}
		}()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	handler := &Handler{
		Config: &cfg,
		root:   root,
		cancel: cancel,
	}

	service := &http.Server{
		Handler:        handler,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   10 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}
	ctx, stop := handleCtrlC(ctx, service)
	defer stop()

	//log.Printf("Starting web server: http://%s/", listener.Addr().String())
	log.Printf("Starting web server: http://localhost:%d/", cfg.Port)
	defer log.Print("Web server stopped")

	err = service.Serve(listener)
	closeErr := service.Close()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return closeErr
}

func main() {
	fmt.Fprintf(os.Stderr, "%s %s-%s-%s by %s\n",
		filepath.Base(os.Args[0]),
		version,
		runtime.GOOS,
		runtime.GOARCH,
		runtime.Version())
	cfg := New()
	struct2flag.BindDefault(cfg)
	flag.Parse()
	if err := cfg.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}
