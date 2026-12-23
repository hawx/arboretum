// Arboretum is a feed aggregator.
package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"time"

	"hawx.me/code/arboretum/internal/data"
	"hawx.me/code/arboretum/internal/garden"
	"hawx.me/code/arboretum/internal/signin"
	"hawx.me/code/arboretum/internal/subscriptions"
	"hawx.me/code/indieauth/v2"
	"hawx.me/code/riviera/subscriptions/opml"
	"hawx.me/code/serve"
)

//go:embed web/static/styles.css web/static/toggle.js
var staticFS embed.FS

func printHelp() {
	fmt.Println(`Usage: arboretum [options]

Arboretum is a feed aggregator.

	--refresh DUR='6h'
	REFRESH=6h
		Time to refresh feeds after. This is the default used, but if
		advice is given in the feed itself it may be ignored.

	--private
	PRIVATE= (use any non-empty value for true)
		Prevent showing any feeds when not signed in.

	--db PATH=':memory:'
	DB=:memory:
		Use the sqlitedb file at the given path.

	--url URL='http://localhost:8080/'
	URL=http://localhost:8080/
		URL arboretum is hosted at.

	--secret BASE64
	SECRET=
	SECRETPATH=
		Base64 string to use for the cookie secret.

	--me URL
	ME=
		Your profile URL used for authenticating with IndieAuth.

	--port PORT='8080'
	PORT=8080
		Serve on given port.

	--socket SOCK
	SOCKET=
		Serve at given socket, instead.`)
}

func addSubs(
	ctx context.Context,
	from interface {
		Subscriptions(context.Context) ([]string, error)
	},
	to interface {
		Subscribe(context.Context, string) error
	},
) error {
	subs, err := from.Subscriptions(ctx)
	if err != nil {
		return err
	}

	for _, sub := range subs {
		if err := to.Subscribe(ctx, sub); err != nil {
			slog.Error("add subscription", slog.String("sub", sub), slog.Any("err", err))
		}
	}

	return nil
}

func importOpml(ctx context.Context, path, dbPath string) (int, error) {
	doc, err := opml.Load(path)
	if err != nil {
		return 0, err
	}

	slog.Info("opening db", slog.String("path", dbPath))
	db, err := data.Open(dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()

	oks := 0
	for _, item := range doc.Body.Outline {
		if err := db.Subscribe(ctx, item.XMLURL); err != nil {
			slog.Error("add subscription", slog.String("sub", item.XMLURL), slog.Any("err", err))
		} else {
			oks++
		}
	}

	return oks, nil
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		refresh = flag.String("refresh", cmp.Or(os.Getenv("REFRESH"), "6h"), "")
		private = flag.Bool("private", cmp.Or(os.Getenv("PRIVATE") != "", false), "")

		dbPath = flag.String("db", cmp.Or(os.Getenv("DB"), ":memory:"), "")

		url    = flag.String("url", cmp.Or(os.Getenv("URL"), "http://localhost:8080"), "")
		secret = flag.String("secret", cmp.Or(os.Getenv("SECRET"), ""), "")
		me     = flag.String("me", cmp.Or(os.Getenv("ME"), ""), "")

		port   = flag.String("port", cmp.Or(os.Getenv("PORT"), "8080"), "")
		socket = flag.String("socket", cmp.Or(os.Getenv("SOCKET"), ""), "")
	)

	flag.Usage = func() { printHelp() }
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	if flag.Arg(0) == "import" {
		file := flag.Arg(1)
		fmt.Println("importing ", file)

		n, err := importOpml(ctx, file, *dbPath)
		if err != nil {
			slog.Error("import opml", slog.Any("err", err))
		} else {
			slog.Info("import opml", slog.Int("added", n))
		}
		return
	}

	if *me == "" {
		slog.Error("--me/ME must be specified")
		os.Exit(1)
	}

	if p := os.Getenv("SECRETPATH"); p != "" {
		secretData, _ := os.ReadFile(p)
		*secret = string(secretData)
	}

	session, err := indieauth.NewSessions(*secret, &indieauth.Config{
		ClientID:    *url,
		RedirectURL: *url + "/callback",
	})
	if err != nil {
		slog.Error("new indieauth session", slog.Any("err", err))
		return
	}

	cacheTimeout, err := time.ParseDuration(*refresh)
	if err != nil {
		slog.Error("parse --refresh/REFRESH", slog.Any("err", err))
		return
	}

	db, err := data.Open(*dbPath)
	if err != nil {
		slog.Error("open database", slog.Any("err", err))
		return
	}
	defer db.Close()

	staticRoot, _ := fs.Sub(staticFS, "web/static")

	hash := sha256.New()
	if err := fs.WalkDir(staticRoot, ".", func(path string, d fs.DirEntry, err error) error {
		if d.IsDir() {
			return nil
		}

		file, err := staticRoot.Open(path)
		if err != nil {
			return fmt.Errorf("open: %w", err)
		}
		defer file.Close()

		if _, err := io.Copy(hash, file); err != nil {
			return fmt.Errorf("copy: %w", err)
		}

		return nil
	}); err != nil {
		slog.Error("calculate hash", slog.Any("err", err))
	}

	staticHash := hex.EncodeToString(hash.Sum(nil))

	garden := garden.New(db, cacheTimeout)

	go func() {
		garden.Run(ctx)
	}()

	if err := addSubs(ctx, db, garden); err != nil {
		slog.Error("add subscriptions", slog.Any("err", err))
		return
	}

	choose := func(a, b http.Handler) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if response, ok := session.SignedIn(r); ok && response.Me == *me {
				a.ServeHTTP(w, r)
			} else {
				b.ServeHTTP(w, r)
			}
		}
	}

	signedIn := func(a http.Handler) http.HandlerFunc {
		return choose(a, http.NotFoundHandler())
	}

	if *private {
		http.HandleFunc("/", choose(
			garden.Handler(true, staticHash),
			signin.Handler(staticHash)))
	} else {
		http.HandleFunc("/", choose(
			garden.Handler(true, staticHash),
			garden.Handler(false, staticHash)))
	}

	http.Handle("/public/", immutable(
		http.StripPrefix("/public",
			http.FileServerFS(staticRoot))))

	http.HandleFunc("/subscriptions.opml", signedIn(
		subscriptions.List(db)))

	http.HandleFunc("/remove", signedIn(
		subscriptions.Remove(db, garden)))

	http.HandleFunc("/add", signedIn(
		subscriptions.Add(db, garden)))

	http.HandleFunc("/sign-in", func(w http.ResponseWriter, r *http.Request) {
		if err := session.RedirectToSignIn(w, r, *me); err != nil {
			slog.Error("sign-in", slog.Any("err", err))
		}
	})
	http.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if err := session.Verify(w, r); err != nil {
			slog.Error("callback", slog.Any("err", err))
		}
		http.Redirect(w, r, "/", http.StatusFound)
	})
	http.HandleFunc("/sign-out", func(w http.ResponseWriter, r *http.Request) {
		if err := session.SignOut(w, r); err != nil {
			slog.Error("sign-out", slog.Any("err", err))
		}
		http.Redirect(w, r, "/", http.StatusFound)
	})

	serve.Serve(*port, *socket, http.DefaultServeMux)
}

func immutable(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		next.ServeHTTP(w, r)
	}
}
