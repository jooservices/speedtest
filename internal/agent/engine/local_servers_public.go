//go:build speedtest_public

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

type libreServerEntry struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Server   string `json:"server"`
	Download string `json:"dlURL"`
	Upload   string `json:"ulURL"`
	Ping     string `json:"pingURL"`
	GetIP    string `json:"getIpURL"`
}

func loadPublicLibreServers(path string) (localLibreServers, error) {
	if path == "" {
		return localLibreServers{}, errors.New("SPEEDTEST_LIBRESPEED_LOCAL_JSON is required in the public agent")
	}
	before, err := os.Stat(path)
	if err != nil || !before.Mode().IsRegular() {
		return localLibreServers{}, errors.New("public LibreSpeed server list must be a readable regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return localLibreServers{}, errors.New("open public LibreSpeed server list")
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(before, current) {
		return localLibreServers{}, errors.New("public LibreSpeed server list changed during open")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxOutput+1))
	if err != nil || len(raw) > maxOutput {
		return localLibreServers{}, errors.New("read public LibreSpeed server list within its size limit")
	}
	var entries []libreServerEntry
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
		return localLibreServers{}, errors.New("public LibreSpeed server list must be a nonempty JSON array")
	}
	options := make([]ServerOption, 0, len(entries))
	seen := make(map[int64]bool, len(entries))
	for _, entry := range entries {
		u, err := url.ParseRequestURI(entry.Server)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" {
			return localLibreServers{}, errors.New("public LibreSpeed servers must use HTTP or HTTPS URLs without credentials or query parameters")
		}
		if entry.ID <= 0 || seen[entry.ID] || strings.TrimSpace(entry.Name) == "" {
			return localLibreServers{}, errors.New("public LibreSpeed servers need unique positive IDs and names")
		}
		for _, target := range []string{entry.Download, entry.Upload, entry.Ping, entry.GetIP} {
			if !relativeEndpoint(target) {
				return localLibreServers{}, fmt.Errorf("public LibreSpeed server %d has an invalid endpoint path", entry.ID)
			}
		}
		seen[entry.ID] = true
		options = append(options, ServerOption{ID: entry.ID, Name: entry.Name, Host: u.Host, Endpoint: entry.Server})
	}
	payload, err := json.Marshal(entries)
	if err != nil {
		return localLibreServers{}, err
	}
	return localLibreServers{payload: payload, options: options}, nil
}

func relativeEndpoint(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Path == "" || u.IsAbs() || u.Host != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
		strings.HasPrefix(value, "/") || strings.Contains(value, "\\") || u.EscapedPath() != value {
		return false
	}
	for _, component := range strings.Split(u.Path, "/") {
		if component == ".." || component == "." {
			return false
		}
	}
	return true
}
