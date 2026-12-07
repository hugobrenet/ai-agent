package config

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// RepositoryConfig holds the forges the om3 backend reads the repositories
// the user names from.
type RepositoryConfig struct {
	// Hosts are the forges read: github.com, the only one supported; empty,
	// the backend has no repository reading.
	Hosts []string
}

// Enabled tells whether repositories are read.
func (c RepositoryConfig) Enabled() bool { return len(c.Hosts) > 0 }

func LoadRepository() (RepositoryConfig, error) {
	return loadRepository(os.Getenv)
}

func loadRepository(getenv func(string) string) (RepositoryConfig, error) {
	cfg := RepositoryConfig{}
	for _, host := range strings.FieldsFunc(getenv("OPENSVC_AI_REPOSITORY_HOSTS"), func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		host = strings.ToLower(host)
		if host != "github.com" {
			return RepositoryConfig{}, fmt.Errorf("parse OPENSVC_AI_REPOSITORY_HOSTS: %q is not a supported forge: github.com only", host)
		}
		if !slices.Contains(cfg.Hosts, host) {
			cfg.Hosts = append(cfg.Hosts, host)
		}
	}
	return cfg, nil
}
