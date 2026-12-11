package config

import (
	"fmt"
	"reflect"
	"strings"
	"time"
)

// ReferenceTable returns the agent.yaml fields as a Markdown table, one row per key
// (nested keys dotted, list items as []), from the same struct tags RenderAgentConfig uses.
func ReferenceTable() string {
	var b strings.Builder
	b.WriteString("| Field | Type | Default | Description |\n|---|---|---|---|\n")
	referenceRows(&b, reflect.TypeOf(AgentConfig{}), reflect.ValueOf(DefaultAgentConfig()), "")
	return b.String()
}

func referenceRows(b *strings.Builder, t reflect.Type, def reflect.Value, prefix string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		key := yamlKey(f)
		if key == "" {
			continue
		}
		path := prefix + key
		ft := f.Type
		dflt := ""
		if def.IsValid() {
			dflt = scalar(def.Field(i))
		}
		if d := f.Tag.Get("default"); d != "" {
			dflt = d
		}
		nested := ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Duration(0)) ||
			ft.Kind() == reflect.Slice || ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Struct
		switch {
		case dflt == "" && !strings.Contains(f.Tag.Get("yaml"), "omitempty"):
			dflt = "required"
		case dflt == "" || nested:
			dflt = "–"
		default:
			dflt = "`" + dflt + "`"
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s |\n", path, typeName(ft), dflt, mdxCell(f.Tag.Get("doc")))

		switch {
		case ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Duration(0)):
			referenceRows(b, ft, reflect.Value{}, path+".")
		case ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Struct:
			referenceRows(b, ft.Elem(), reflect.Value{}, path+".")
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			referenceRows(b, ft.Elem(), reflect.Value{}, path+"[].")
		}
	}
}

func typeName(t reflect.Type) string {
	if t == reflect.TypeOf(time.Duration(0)) {
		return "duration"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return typeName(t.Elem())
	case reflect.Struct:
		return "object"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Struct {
			return "list of objects"
		}
		return "list of " + typeName(t.Elem()) + "s"
	default:
		return t.Kind().String()
	}
}

// mdxCell escapes what a Markdown table cell or MDX would read as syntax.
var mdxCell = strings.NewReplacer("|", `\|`, "{", `\{`, "}", `\}`, "<", "&lt;", ">", "&gt;", "\n", " ").Replace
