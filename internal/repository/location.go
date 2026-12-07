// Package repository reads the public git repositories a user names, for
// the model to tell how a project builds and runs: the refs of a
// repository, through the git protocol, and the files of one of its
// commits, from the archive its forge serves, in memory. It reads GitHub
// only, and public repositories only: it sends no credential.
package repository

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

const (
	// Host is the forge the repositories are read from.
	Host = "github.com"
	// MaxURLBytes bounds the URL of a repository, MaxRefBytes a ref and
	// MaxPathBytes a path in it.
	MaxURLBytes  = 512
	MaxRefBytes  = 128
	MaxPathBytes = 512
)

var (
	// ErrInvalid is a URL, a ref or a path that names no repository, ref
	// or file of one.
	ErrInvalid = errors.New("invalid")
	// ErrNotFound is a repository the forge does not serve: missing, or
	// private, which it does not tell apart.
	ErrNotFound = errors.New("not found")
	// ErrUnknownRef is a ref the repository does not have.
	ErrUnknownRef = errors.New("unknown ref")
	// ErrTooLarge is a repository past the bounds of a read.
	ErrTooLarge = errors.New("too large")
	// ErrUnavailable is a forge that could not be read.
	ErrUnavailable = errors.New("unavailable")
	// ErrBusy is a read refused while the reads at once are taken.
	ErrBusy = errors.New("busy")
)

var (
	// ownerName is a GitHub user or organization, repoName a repository.
	ownerName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoName  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	// refName is a branch, a tag or a commit, as git allows them, bounded.
	refName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/+-]{0,127}$`)
)

// Location is the repository a URL names, and the ref and the path it names
// in it, such as the branch and the file of a link to a file.
type Location struct {
	Owner string
	Name  string
	Ref   string
	Path  string
}

// Repository names the repository, such as github.com/opensvc/om3.
func (l Location) Repository() string {
	return Host + "/" + l.Owner + "/" + l.Name
}

// ParseURL reads the repository a URL names: https://github.com/<owner>/<name>,
// with .git or without, its scheme or www left out, the SSH form
// git@github.com:<owner>/<name>.git, or a link to a branch, a directory or a
// file in it, .../tree/<ref>/<path> or .../blob/<ref>/<path>, or to a release,
// .../releases/tag/<tag>. A ref holding a slash is read up to its first one:
// the ref argument names it whole.
func ParseURL(raw string) (Location, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxURLBytes {
		return Location{}, fmt.Errorf("%w: a repository URL of 1 to %d bytes is required", ErrInvalid, MaxURLBytes)
	}
	switch {
	case strings.HasPrefix(raw, "git@"):
		host, rest, ok := strings.Cut(strings.TrimPrefix(raw, "git@"), ":")
		if !ok {
			return Location{}, fmt.Errorf("%w: %q is no repository URL", ErrInvalid, raw)
		}
		raw = "https://" + host + "/" + rest
	case strings.HasPrefix(raw, "ssh://git@"):
		raw = "https://" + strings.TrimPrefix(raw, "ssh://git@")
	case !strings.Contains(raw, "://"):
		raw = "https://" + raw
	}
	link, err := url.Parse(raw)
	if err != nil || (link.Scheme != "https" && link.Scheme != "http") || link.User != nil || link.Port() != "" {
		return Location{}, fmt.Errorf("%w: %q is no repository URL", ErrInvalid, raw)
	}
	if host := strings.TrimPrefix(strings.ToLower(link.Hostname()), "www."); host != Host {
		return Location{}, fmt.Errorf("%w: %s is not a forge this agent reads, only %s", ErrInvalid, link.Hostname(), Host)
	}
	segments := strings.Split(strings.Trim(link.Path, "/"), "/")
	if len(segments) < 2 {
		return Location{}, fmt.Errorf("%w: %q names no repository, such as https://%s/<owner>/<name>", ErrInvalid, raw, Host)
	}
	location := Location{Owner: segments[0], Name: strings.TrimSuffix(segments[1], ".git")}
	if !ownerName.MatchString(location.Owner) || !repoName.MatchString(location.Name) || location.Name == "." || location.Name == ".." {
		return Location{}, fmt.Errorf("%w: %q names no repository, such as https://%s/<owner>/<name>", ErrInvalid, raw, Host)
	}
	rest := segments[2:]
	switch {
	case len(rest) >= 2 && (rest[0] == "tree" || rest[0] == "blob"):
		location.Ref, location.Path = rest[1], strings.Join(rest[2:], "/")
	case len(rest) >= 3 && rest[0] == "releases" && rest[1] == "tag":
		location.Ref = rest[2]
	}
	if location.Ref != "" {
		if location.Ref, err = CleanRef(location.Ref); err != nil {
			return Location{}, err
		}
	}
	if location.Path != "" {
		if location.Path, err = CleanPath(location.Path); err != nil {
			return Location{}, err
		}
	}
	return location, nil
}

// CleanRef checks a branch, a tag or a commit.
func CleanRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if !refName.MatchString(ref) || strings.Contains(ref, "..") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") {
		return "", fmt.Errorf("%w: %q is no branch, tag or commit", ErrInvalid, ref)
	}
	return ref, nil
}

// CleanPath gives a path in a repository relative to its root, such as
// deploy/Dockerfile for /deploy/Dockerfile or ./deploy/Dockerfile; empty for
// the root.
func CleanPath(name string) (string, error) {
	name = strings.TrimSpace(name)
	if len(name) > MaxPathBytes || strings.ContainsAny(name, "\x00\\") {
		return "", fmt.Errorf("%w: %q is no path in a repository", ErrInvalid, name)
	}
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	if clean == "" || clean == "." {
		return "", nil
	}
	return clean, nil
}
