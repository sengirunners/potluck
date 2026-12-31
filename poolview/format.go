package poolview

import (
	"encoding/json"
	"slices"
	"strings"
)

// Format is one way to write a view: a pure function from the view to
// bytes, and the media type of what it writes. A new format is one entry in
// Formats and its function; the route (?format=) and the command (--format)
// read this table. The MCP tool pool_view does not: it answers the view's
// JSON, its lists cut to a page (mcp/pool.go).
type Format struct {
	Name        string
	ContentType string
	Write       func(View) ([]byte, error)
}

// Formats are the view's formats; the first is the default.
var Formats = []Format{
	{Name: "json", ContentType: "application/json", Write: writeJSON},
	{Name: "prometheus", ContentType: "text/plain; version=0.0.4; charset=utf-8", Write: writePrometheus},
}

// FormatNamed is the format called name ("" the default); false for none.
func FormatNamed(name string) (Format, bool) {
	if name == "" {
		return Formats[0], true
	}
	i := slices.IndexFunc(Formats, func(f Format) bool { return f.Name == name })
	if i < 0 {
		return Format{}, false
	}
	return Formats[i], true
}

// FormatNames are the formats' names, for a usage line.
func FormatNames() string {
	var names []string
	for _, f := range Formats {
		names = append(names, f.Name)
	}
	return strings.Join(names, ", ")
}

// writeJSON is the view itself, one line.
func writeJSON(v View) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
