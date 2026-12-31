package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"text/template"
	"unicode"
)

//go:embed dashboard.html dashboard
var dashboardSource embed.FS

var configDashboardHTML, configDashboardError = assembleModelRouterDashboard(dashboardSource)

// Render only numeric data so display order uses the same Unicode tables as
// routeKey, independent of the browser's Unicode version.
func dashboardRouteOrderIdentity() (string, error) {
	var data struct {
		Lower [][2]rune `json:"lower"`
		Space []rune    `json:"space"`
	}
	for _, span := range unicode.CaseRanges {
		for cp := span.Lo; cp <= span.Hi; cp++ {
			r := rune(cp)
			if lower := unicode.ToLower(r); lower != r {
				data.Lower = append(data.Lower, [2]rune{r, lower})
			}
		}
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.IsSpace(r) {
			data.Space = append(data.Space, r)
		}
	}
	encoded, err := json.Marshal(data)
	return string(encoded), err
}

func assembleModelRouterDashboard(source fs.FS) ([]byte, error) {
	shell, err := fs.ReadFile(source, "dashboard.html")
	if err != nil {
		return nil, fmt.Errorf("read dashboard shell: %w", err)
	}

	page, err := template.New("dashboard.html").Funcs(template.FuncMap{
		"routeOrderIdentity": dashboardRouteOrderIdentity,
		"include": func(path string) (string, error) {
			content, err := fs.ReadFile(source, path)
			if err != nil {
				return "", fmt.Errorf("read dashboard asset %q: %w", path, err)
			}
			return string(content), nil
		},
	}).Parse(string(shell))
	if err != nil {
		return nil, fmt.Errorf("parse dashboard shell: %w", err)
	}

	var rendered bytes.Buffer
	if err := page.Execute(&rendered, nil); err != nil {
		return nil, fmt.Errorf("assemble dashboard: %w", err)
	}
	return rendered.Bytes(), nil
}
