package repository

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxArchiveBytes bounds the compressed archive of a commit, the book of
	// OpenSVC weighing 20 MB with its images (2026-12); maxUnzippedBytes the
	// archive unzipped, every entry read through; maxArchiveEntries and
	// maxNameBytes its entries and their names.
	maxArchiveBytes   = 64 << 20
	maxUnzippedBytes  = 512 << 20
	maxArchiveEntries = 100_000
	maxNameBytes      = 16 << 20
	// maxListed bounds the files of the tree kept, past which they are
	// counted only.
	maxListed = 20_000
	// maxKeptFileBytes bounds a file whose text is kept, and maxKeptBytes
	// the texts kept of a commit; the deployment files take up to
	// maxDeploymentBytes more, kept though the others took the bound.
	maxKeptFileBytes   = 64 << 10
	maxKeptBytes       = 8 << 20
	maxDeploymentBytes = 1 << 20
)

// Entry is a file of the tree of a commit and its size.
type Entry struct {
	Path string
	Size int64
}

// FileState tells what a snapshot holds of a path.
type FileState int

const (
	// FileKept is a file whose text is kept.
	FileKept FileState = iota
	// FileMissing is a path that is no file nor directory of the tree.
	FileMissing
	// FileDirectory is a directory.
	FileDirectory
	// FileWithheld is a file that may hold a secret, such as .env or a
	// private key, whose text is never given.
	FileWithheld
	// FileNotText is a binary file, or one past maxKeptFileBytes.
	FileNotText
	// FileNotKept is a text file left out by the bound of the texts kept.
	FileNotKept
	// FileUnlisted is a path of a tree too large to be listed whole: it
	// may be a file the snapshot did not keep.
	FileUnlisted
)

// Snapshot is the tree of a commit of a repository and the texts kept of its
// files, read once from its archive.
type Snapshot struct {
	// Entries are the files of the tree, sorted by path: maxListed, and
	// the files of the root and the deployment files past them, maxListed
	// more; Unlisted counts the others, of which nothing is kept.
	Entries  []Entry
	Unlisted int
	// Unsafe counts the files left out because their names hold control or
	// format characters, such as a line break: a name goes to the model as
	// it is.
	Unsafe int
	texts  map[string]string
	states map[string]FileState
	dirs   map[string]int
	weight int
	// listed and extra count the entries within maxListed and past it.
	listed, extra int
}

// entryWeight is what a map entry or a slice entry holds beside its key,
// roughly.
const entryWeight = 48

// Weight is what the snapshot holds in memory, roughly.
func (s *Snapshot) Weight() int { return s.weight }

// Files counts the files of the tree.
func (s *Snapshot) Files() int { return len(s.Entries) + s.Unlisted }

// File gives the text of a file of the tree, or what keeps it from being
// given.
func (s *Snapshot) File(name string) (string, FileState) {
	if name == "" || s.dirs[name] > 0 {
		return "", FileDirectory
	}
	if text, ok := s.texts[name]; ok {
		return text, FileKept
	}
	if state, ok := s.states[name]; ok {
		return "", state
	}
	if s.Unlisted > 0 {
		return "", FileUnlisted
	}
	return "", FileMissing
}

// Size gives the size of a file of the tree, -1 when it is not listed.
func (s *Snapshot) Size(name string) int64 {
	index, found := slices.BinarySearchFunc(s.Entries, name, func(entry Entry, name string) int { return strings.Compare(entry.Path, name) })
	if !found {
		return -1
	}
	return s.Entries[index].Size
}

// NewSnapshot makes the snapshot of a tree from the texts of its files, by
// their paths, with the rules of an archive read but its bounds: a file that
// may hold a secret is withheld, a binary or large one is not kept.
func NewSnapshot(files map[string]string) *Snapshot {
	snapshot := &Snapshot{texts: map[string]string{}, states: map[string]FileState{}, dirs: map[string]int{}}
	for name, text := range files {
		if !safeName(name) {
			snapshot.Unsafe++
			continue
		}
		if !snapshot.list(name, int64(len(text))) {
			continue
		}
		switch {
		case withheld(name):
			snapshot.state(name, FileWithheld)
		case len(text) > maxKeptFileBytes || !isText([]byte(text)):
			snapshot.state(name, FileNotText)
		default:
			snapshot.texts[name] = text
			snapshot.weight += len(name) + len(text) + entryWeight
		}
	}
	slices.SortFunc(snapshot.Entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	return snapshot
}

// list adds a file to the tree, and its directories, and tells whether it
// is listed: past maxListed, only a file of the root or a deployment file,
// maxListed more; the others are counted, nothing kept of them.
func (s *Snapshot) list(name string, size int64) bool {
	switch {
	case s.listed < maxListed:
		s.listed++
	case s.extra < maxListed && (!strings.Contains(name, "/") || DeploymentRank(name) >= 0):
		s.extra++
	default:
		s.Unlisted++
		return false
	}
	s.Entries = append(s.Entries, Entry{Path: name, Size: size})
	s.weight += len(name) + entryWeight
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if s.dirs[dir] == 0 {
			s.weight += len(dir) + entryWeight
		}
		s.dirs[dir]++
	}
	return true
}

// state records what keeps a listed file from being given.
func (s *Snapshot) state(name string, state FileState) {
	s.states[name] = state
	s.weight += len(name) + entryWeight
}

// safeName tells a path that may go to the model as it is: valid UTF-8,
// without a control or a format character, such as a line break or a
// bidirectional override, nor a line or paragraph separator.
func safeName(name string) bool {
	if !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

// readArchive reads the archive of a commit, a tar.gz served at link, in a
// stream: its tree, and the texts of its files within the bounds, nothing
// written on disk. A 404 is a commit the repository does not have, or a
// repository it does not serve.
func readArchive(ctx context.Context, client *http.Client, link, repository string) (*Snapshot, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: read the archive of %s: %v", ErrUnavailable, repository, err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: no archive of %s at this ref", ErrUnknownRef, repository)
	default:
		return nil, fmt.Errorf("%w: read the archive of %s: %s", ErrUnavailable, repository, response.Status)
	}
	if response.ContentLength > maxArchiveBytes {
		return nil, fmt.Errorf("%w: the archive of %s weighs more than %d MiB", ErrTooLarge, repository, maxArchiveBytes>>20)
	}
	unzipped, err := gzip.NewReader(&boundedReader{r: response.Body, left: maxArchiveBytes, what: fmt.Sprintf("the archive of %s weighs more than %d MiB", repository, maxArchiveBytes>>20)})
	if err != nil {
		return nil, archiveError(repository, err)
	}
	archive := tar.NewReader(&boundedReader{r: unzipped, left: maxUnzippedBytes, what: fmt.Sprintf("the archive of %s unzips to more than %d MiB", repository, maxUnzippedBytes>>20)})
	snapshot := &Snapshot{texts: map[string]string{}, states: map[string]FileState{}, dirs: map[string]int{}}
	var (
		entries, names       int
		kept, deploymentKept int
	)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, archiveError(repository, err)
		}
		if entries++; entries > maxArchiveEntries {
			return nil, fmt.Errorf("%w: %s holds more than %d entries", ErrTooLarge, repository, maxArchiveEntries)
		}
		if names += len(header.Name) + len(header.Linkname); names > maxNameBytes {
			return nil, fmt.Errorf("%w: the entry names of %s weigh more than %d MiB", ErrTooLarge, repository, maxNameBytes>>20)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		// The archive holds the tree under one root directory, such as
		// book.opensvc.com-main/.
		_, rel, ok := strings.Cut(path.Clean(header.Name), "/")
		if !ok || rel == "" || len(rel) > MaxPathBytes || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
			continue
		}
		if !safeName(rel) {
			snapshot.Unsafe++
			continue
		}
		if !snapshot.list(rel, header.Size) {
			continue
		}
		switch {
		case withheld(rel):
			snapshot.state(rel, FileWithheld)
			continue
		case header.Size > maxKeptFileBytes:
			snapshot.state(rel, FileNotText)
			continue
		}
		deployment := DeploymentRank(rel) >= 0
		if !deployment && kept+int(header.Size) > maxKeptBytes || deployment && deploymentKept+int(header.Size) > maxDeploymentBytes {
			snapshot.state(rel, FileNotKept)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(archive, maxKeptFileBytes+1))
		if err != nil {
			return nil, archiveError(repository, err)
		}
		if len(data) > maxKeptFileBytes || !isText(data) {
			snapshot.state(rel, FileNotText)
			continue
		}
		if deployment {
			deploymentKept += len(data)
		} else {
			kept += len(data)
		}
		snapshot.texts[rel] = string(data)
		snapshot.weight += len(rel) + len(data) + entryWeight
	}
	if entries == 0 {
		return nil, fmt.Errorf("%w: the archive of %s is empty", ErrUnavailable, repository)
	}
	slices.SortFunc(snapshot.Entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	return snapshot, nil
}

// archiveError tells a read past a bound from a broken archive.
func archiveError(repository string, err error) error {
	var bound *boundError
	if errors.As(err, &bound) {
		return fmt.Errorf("%w: %s", ErrTooLarge, bound.what)
	}
	return fmt.Errorf("%w: read the archive of %s: %v", ErrUnavailable, repository, err)
}

// isText tells a text file: UTF-8 without a NUL byte.
func isText(data []byte) bool {
	return !bytes.Contains(data, []byte{0}) && utf8.Valid(data)
}

// withheld tells a file that may hold a secret, whose text is never given,
// even in a public repository: an environment file, other than an example,
// a private key, a keystore, credentials of a package manager.
func withheld(name string) bool {
	base := strings.ToLower(path.Base(name))
	if base == ".env" || strings.HasPrefix(base, ".env.") && !isExample(base) {
		return true
	}
	switch base {
	case "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", ".netrc", ".npmrc", ".pypirc", ".git-credentials", ".htpasswd":
		return true
	}
	switch path.Ext(base) {
	case ".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx":
		return true
	}
	return false
}

// isExample tells an environment file that documents the variables, such
// as .env.example, rather than holding their values.
func isExample(base string) bool {
	for _, word := range []string{"example", "sample", "template", "dist", "defaults"} {
		if strings.Contains(base, word) {
			return true
		}
	}
	return false
}

// DeploymentRank ranks a file that tells how a project builds and runs, the
// lowest first: the container files, the compose files, the documented
// environment, the manifests of its language and of its build, the
// deployment manifests, the README of the root, then the CI workflows, which
// may name the image published; -1 for any other file. A file deeper than 3
// directories is none.
func DeploymentRank(name string) int {
	depth := strings.Count(name, "/")
	if depth > 3 {
		return -1
	}
	base := path.Base(name)
	lower := strings.ToLower(base)
	ext := path.Ext(lower)
	yaml := ext == ".yml" || ext == ".yaml"
	switch {
	case lower == "dockerfile" || lower == "containerfile" || strings.HasPrefix(lower, "dockerfile.") || strings.HasSuffix(lower, ".dockerfile") || strings.HasPrefix(lower, "containerfile."):
		return 0
	case yaml && (strings.HasPrefix(lower, "docker-compose") || strings.HasPrefix(lower, "compose")) && depth <= 2:
		return 1
	case lower == "env.example" || strings.HasPrefix(lower, ".env.") && isExample(lower) && depth <= 2:
		return 2
	case depth == 0 && slices.Contains([]string{"package.json", "go.mod", "requirements.txt", "pyproject.toml", "pipfile", "gemfile", "pom.xml", "build.gradle", "build.gradle.kts", "cargo.toml", "composer.json", "mix.exs", "procfile", "makefile", "mkdocs.yml", "book.toml", "hugo.toml", "nginx.conf"}, lower):
		return 3
	case lower == "chart.yaml" || lower == "values.yaml" && depth >= 1 || ext == ".service" && depth <= 2:
		return 4
	case depth == 0 && (lower == "readme" || strings.HasPrefix(lower, "readme.")):
		return 5
	case IsWorkflow(name):
		return 6
	}
	return -1
}

// IsWorkflow tells a CI workflow, of GitHub or of GitLab.
func IsWorkflow(name string) bool {
	ext := path.Ext(name)
	return (ext == ".yml" || ext == ".yaml") && strings.HasPrefix(name, ".github/workflows/") && strings.Count(name, "/") == 2 || name == ".gitlab-ci.yml"
}

// imagePublishing are the words of a workflow that builds and pushes a
// container image: an action or a command that pushes, a login to a
// registry, the image of the registry of GitLab. An image a job runs, such
// as the database of a test, is none.
var imagePublishing = []string{"docker/build-push-action", "docker/login-action", "docker push", "docker buildx build", "podman push", "buildah push", "push-to-registry", "kaniko", "ci_registry_image"}

// PublishesImage tells whether a CI workflow builds or pushes a container
// image, which then names it: the others, tests or lint, tell nothing of
// how the project runs.
func PublishesImage(text string) bool {
	lower := strings.ToLower(text)
	for _, word := range imagePublishing {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}

// DeploymentFiles gives the deployment files of the tree, by their rank,
// then by their path.
func (s *Snapshot) DeploymentFiles() []string {
	var files []string
	for _, entry := range s.Entries {
		if DeploymentRank(entry.Path) >= 0 {
			files = append(files, entry.Path)
		}
	}
	slices.SortStableFunc(files, func(a, b string) int { return DeploymentRank(a) - DeploymentRank(b) })
	return files
}

// noise are the directories of dependencies or of a build, which a tree
// counts without listing.
var noise = []string{"node_modules", "vendor", "third_party", ".git", "dist", "build", "target", "__pycache__", ".venv", "venv"}

// Tree gives the tree under dir, the root when empty, a line per file or
// directory, with its full path: depth directories deep, a deeper or a noise
// directory counted, at most perDir entries of a directory and maxLines
// lines in all, the others counted.
func (s *Snapshot) Tree(dir string, depth, perDir, maxLines int) string {
	children := map[string][]string{}
	sizes := map[string]int64{}
	seen := map[string]bool{}
	for _, entry := range s.Entries {
		sizes[entry.Path] = entry.Size
		parent := path.Dir(entry.Path)
		if parent == "." {
			parent = ""
		}
		children[parent] = append(children[parent], entry.Path)
		for parent != "" {
			grand := path.Dir(parent)
			if grand == "." {
				grand = ""
			}
			if !seen[parent] {
				seen[parent] = true
				children[grand] = append(children[grand], parent+"/")
			}
			parent = grand
		}
	}
	var (
		lines []string
		left  int
	)
	var walk func(dir string, level int)
	walk = func(dir string, level int) {
		list := slices.Clone(children[dir])
		// The directories first, then the files, each by path.
		slices.SortFunc(list, func(a, b string) int {
			if da, db := strings.HasSuffix(a, "/"), strings.HasSuffix(b, "/"); da != db {
				if da {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		for index, child := range list {
			if index >= perDir || len(lines) >= maxLines {
				left += len(list) - index
				if len(lines) < maxLines {
					lines = append(lines, fmt.Sprintf("%s… %d more entries", strings.Repeat("  ", level), len(list)-index))
				}
				return
			}
			indent := strings.Repeat("  ", level)
			if !strings.HasSuffix(child, "/") {
				lines = append(lines, fmt.Sprintf("%s%s (%s)", indent, child, ByteSize(sizes[child])))
				continue
			}
			name := strings.TrimSuffix(child, "/")
			if level+1 >= depth || slices.Contains(noise, path.Base(name)) {
				lines = append(lines, fmt.Sprintf("%s%s (%s)", indent, child, files(s.dirs[name])))
				continue
			}
			lines = append(lines, indent+child)
			walk(name, level+1)
		}
	}
	walk(dir, 0)
	text := strings.Join(lines, "\n")
	if left > 0 && len(lines) >= maxLines {
		text += "\n… the tree goes on: read a directory with paths for its entries"
	}
	return text
}

// files counts files for a reader, such as 1 file or 3 files.
func files(count int) string {
	if count == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", count)
}

// ByteSize writes a size for a reader, such as 1.2 KiB.
func ByteSize(size int64) string {
	switch {
	case size < 1<<10:
		return fmt.Sprintf("%d B", size)
	case size < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(size)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(size)/(1<<20))
}

// boundError is a read past a bound.
type boundError struct{ what string }

func (e *boundError) Error() string { return e.what }

// boundedReader fails past left bytes, rather than reading on.
type boundedReader struct {
	r    io.Reader
	left int64
	what string
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.left <= 0 {
		// One byte more tells a stream of exactly the bound from a longer
		// one.
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n == 0 {
			if err != nil && err != io.EOF {
				return 0, err
			}
			return 0, io.EOF
		}
		return 0, &boundError{what: b.what}
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}
