package ui

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed templates assets icons
var files embed.FS

// pages are for a UI without a path. New replaces link for its own.
var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"icon": icon,
	"link": func(path string) string { return path },
	"when": func(m *moment) string { return m.short() },
}).ParseFS(files, "templates/*.html"))

var icons = loadIcons()

var svgStart = regexp.MustCompile(`(?s)<!--.*?-->|\s*class="[^"]*"`)

func loadIcons() map[string]string {
	loaded := make(map[string]string)
	names, err := fs.Glob(files, "icons/*.svg")
	if err != nil {
		panic(err)
	}
	for _, name := range names {
		data, err := files.ReadFile(name)
		if err != nil {
			panic(err)
		}
		loaded[strings.TrimSuffix(path.Base(name), ".svg")] = strings.Join(strings.Fields(svgStart.ReplaceAllString(string(data), "")), " ")
	}
	return loaded
}

// icon returns an embedded icon. Classes for it belong in the templates, because Tailwind doesn't look for them here. Both arguments come from gruntled's own code, never from a run.
func icon(name, class string) template.HTML {
	svg, found := icons[name]
	if !found {
		panic("no icon " + name)
	}
	return template.HTML(strings.Replace(svg, "<svg", `<svg aria-hidden="true" class="icon `+class+`"`, 1))
}

type assetFile struct {
	data      []byte
	kind, tag string
}

var assets = loadAssets()

func loadAssets() map[string]assetFile {
	kinds := map[string]string{
		".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml",
		".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8",
	}
	loaded, licenses := make(map[string][]byte), make(map[string][]byte)
	err := fs.WalkDir(files, "assets", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := files.ReadFile(name)
		if path.Dir(name) == "assets/licenses" {
			licenses[path.Base(name)] = data
		} else {
			loaded[strings.TrimPrefix(name, "assets/")] = data
		}
		return err
	})
	if err != nil {
		panic(err)
	}
	// Everyone who gets the files must be able to get their licences too.
	var all bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(licenses)) {
		all.WriteString("=== " + strings.TrimSuffix(name, path.Ext(name)) + " ===\n\n")
		all.Write(licenses[name])
		all.WriteString("\n")
	}
	loaded["licenses.txt"] = all.Bytes()

	served := make(map[string]assetFile, len(loaded))
	for name, data := range loaded {
		sum := sha256.Sum256(data)
		served[name] = assetFile{data, kinds[path.Ext(name)], `"` + hex.EncodeToString(sum[:8]) + `"`}
	}
	return served
}

func asset(w http.ResponseWriter, r *http.Request) {
	file, found := assets[r.PathValue("file")]
	if !found {
		http.NotFound(w, r)
		return
	}
	// These aren't private, but a new version of gruntled can change them.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", file.kind)
	w.Header().Set("ETag", file.tag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file.data))
}
