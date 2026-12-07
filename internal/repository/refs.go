package repository

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxRefsBytes bounds the refs the forge advertises, HEAD, the branch
	// asked and the tags, om3 advertising some 15 KB of them (2026-12): past
	// it, the tags left are not read.
	maxRefsBytes = 1 << 20
	// maxTags bounds the tags given, the newest first.
	maxTags = 20
)

// commitID is a commit, abbreviated or whole.
var commitID = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// fullID is an object ID as the git protocol gives it.
var fullID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// refs are the refs of a repository a read needs: the branch HEAD points
// to, the branch asked, and the tags, each with its commit.
type refs struct {
	head       string
	headCommit string
	branches   map[string]string
	tags       map[string]string
	// cut tells that the tags were too many to be read whole.
	cut bool
}

// listRefs asks the forge the refs of the repository with the ls-refs
// command of the git protocol v2: HEAD, the branch named, and the tags,
// peeled to their commits. GitHub does not tell a private repository from a
// missing one: both are ErrNotFound.
func listRefs(ctx context.Context, client *http.Client, base string, location Location, branch string) (refs, error) {
	var body bytes.Buffer
	pkt := func(line string) { fmt.Fprintf(&body, "%04x%s", len(line)+4, line) }
	pkt("command=ls-refs\n")
	body.WriteString("0001")
	pkt("peel\n")
	pkt("symrefs\n")
	pkt("ref-prefix HEAD\n")
	if branch != "" {
		pkt("ref-prefix refs/heads/" + branch + "\n")
	}
	pkt("ref-prefix refs/tags/\n")
	body.WriteString("0000")
	link := base + "/" + location.Owner + "/" + location.Name + ".git/git-upload-pack"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, link, &body)
	if err != nil {
		return refs{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	request.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	request.Header.Set("Accept", "application/x-git-upload-pack-result")
	request.Header.Set("Git-Protocol", "version=2")
	response, err := client.Do(request)
	if err != nil {
		return refs{}, fmt.Errorf("%w: read the refs of %s: %v", ErrUnavailable, location.Repository(), err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return refs{}, fmt.Errorf("%w: %s", ErrNotFound, location.Repository())
	default:
		return refs{}, fmt.Errorf("%w: read the refs of %s: %s", ErrUnavailable, location.Repository(), response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxRefsBytes+1))
	if err != nil {
		return refs{}, fmt.Errorf("%w: read the refs of %s: %v", ErrUnavailable, location.Repository(), err)
	}
	found, err := parseRefs(data, len(data) > maxRefsBytes)
	if err != nil {
		return refs{}, fmt.Errorf("%w: read the refs of %s: %v", ErrUnavailable, location.Repository(), err)
	}
	return found, nil
}

// parseRefs reads the answer of ls-refs: a pkt-line per ref, its object,
// its name, then its attributes, symref-target and peeled. A cut answer
// keeps the refs it holds whole: HEAD and the branches come before the tags.
func parseRefs(data []byte, cut bool) (refs, error) {
	found := refs{branches: map[string]string{}, tags: map[string]string{}}
	// An answer cut before its flush is cut, even at the end of a line.
	flushed := false
	for len(data) > 0 {
		if len(data) < 4 {
			if cut {
				found.cut = true
				break
			}
			return refs{}, fmt.Errorf("malformed pkt-line")
		}
		size, err := strconv.ParseUint(string(data[:4]), 16, 16)
		if err != nil {
			return refs{}, fmt.Errorf("malformed pkt-line length")
		}
		if size < 4 {
			// A flush ends the list; a delimiter or a response end is
			// passed over.
			data = data[4:]
			if size == 0 {
				flushed = true
				break
			}
			continue
		}
		if int(size) > len(data) {
			if cut {
				found.cut = true
				break
			}
			return refs{}, fmt.Errorf("pkt-line past the answer")
		}
		line := strings.TrimSuffix(string(data[4:size]), "\n")
		data = data[size:]
		if message, ok := strings.CutPrefix(line, "ERR "); ok {
			return refs{}, fmt.Errorf("the forge refused: %.200s", message)
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !fullID.MatchString(fields[0]) {
			continue
		}
		commit, name, target := fields[0], fields[1], ""
		for _, attribute := range fields[2:] {
			if peeled, ok := strings.CutPrefix(attribute, "peeled:"); ok && fullID.MatchString(peeled) {
				commit = peeled
			}
			if value, ok := strings.CutPrefix(attribute, "symref-target:"); ok {
				target = value
			}
		}
		// A name past the bounds of a ref is left out: it would go to the
		// model as it is.
		switch {
		case name == "HEAD":
			if branch := strings.TrimPrefix(target, "refs/heads/"); validRef(branch) {
				found.head, found.headCommit = branch, commit
			}
		case strings.HasPrefix(name, "refs/heads/"):
			if branch := strings.TrimPrefix(name, "refs/heads/"); validRef(branch) {
				found.branches[branch] = commit
			}
		case strings.HasPrefix(name, "refs/tags/"):
			if tag := strings.TrimPrefix(name, "refs/tags/"); validRef(tag) {
				found.tags[tag] = commit
			}
		}
	}
	found.cut = found.cut || cut && !flushed
	return found, nil
}

// resolve gives the ref to read and its commit: the default branch when ref
// is empty; a branch or a tag of that name; else a commit, as it is named,
// which the archive then tells whether it exists.
func (r refs) resolve(ref string) (name, commit string, err error) {
	switch {
	case ref == "":
		if r.head == "" || r.headCommit == "" {
			return "", "", fmt.Errorf("%w: the repository has no default branch, such as an empty repository", ErrUnknownRef)
		}
		return r.head, r.headCommit, nil
	case r.branches[ref] != "":
		return ref, r.branches[ref], nil
	case r.tags[ref] != "":
		return ref, r.tags[ref], nil
	case commitID.MatchString(strings.ToLower(ref)):
		return strings.ToLower(ref), strings.ToLower(ref), nil
	}
	if r.cut {
		return "", "", fmt.Errorf("%w: %q is no branch, and the tags are too many to tell whether it is one of them", ErrUnknownRef, ref)
	}
	return "", "", fmt.Errorf("%w: %q is no branch, tag or commit of the repository", ErrUnknownRef, ref)
}

// newestTags gives the tags newest first, at most maxTags: the versions by
// their numbers, such as v1.10.0 before v1.9.2 and v1.0.0 before
// v1.0.0-rc2, then the other tags, by name, the last first.
func (r refs) newestTags() []string {
	all := make([]string, 0, len(r.tags))
	for name := range r.tags {
		all = append(all, name)
	}
	slices.SortFunc(all, func(a, b string) int { return compareTags(b, a) })
	if len(all) > maxTags {
		all = all[:maxTags]
	}
	return all
}

// tagVersion is a version a tag names: v1, v1.2, v1.2.3, then a
// pre-release, such as v3.0.0-rc56 or 2.0.0-alpha.3.
var tagVersion = regexp.MustCompile(`^[vV]?(\d{1,9})(?:\.(\d{1,9}))?(?:\.(\d{1,9}))?(?:[-+](.+))?$`)

// compareTags orders two tags, a total order: any version before any other
// tag; versions by major, minor and patch, a release after its
// pre-releases, pre-releases by their words and numbers; then by name.
func compareTags(a, b string) int {
	ma, mb := tagVersion.FindStringSubmatch(a), tagVersion.FindStringSubmatch(b)
	switch {
	case ma == nil && mb == nil:
		return strings.Compare(a, b)
	case ma == nil:
		return -1
	case mb == nil:
		return 1
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			return cmp.Compare(x, y)
		}
	}
	switch pa, pb := ma[4], mb[4]; {
	case pa == pb:
	case pa == "":
		return 1
	case pb == "":
		return -1
	default:
		if c := compareNatural(pa, pb); c != 0 {
			return c
		}
	}
	return strings.Compare(a, b)
}

// compareNatural orders two words, their runs of digits by number, such as
// rc9 before rc56.
func compareNatural(a, b string) int {
	for a != "" && b != "" {
		ra, rb := run(a), run(b)
		a, b = a[len(ra):], b[len(rb):]
		da, db := ra[0] >= '0' && ra[0] <= '9', rb[0] >= '0' && rb[0] <= '9'
		if da && db {
			// Numbers of any length: the longer without its leading zeros
			// is the greater.
			ta, tb := strings.TrimLeft(ra, "0"), strings.TrimLeft(rb, "0")
			if len(ta) != len(tb) {
				return cmp.Compare(len(ta), len(tb))
			}
			if c := strings.Compare(ta, tb); c != 0 {
				return c
			}
		}
		if c := strings.Compare(ra, rb); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

// run gives the first run of digits or of other characters of a word.
func run(word string) string {
	digit := word[0] >= '0' && word[0] <= '9'
	for i := 1; i < len(word); i++ {
		if (word[i] >= '0' && word[i] <= '9') != digit {
			return word[:i]
		}
	}
	return word
}

// validRef tells a ref name the agent gives the model: bounded, of the
// characters of a branch or a tag.
func validRef(name string) bool {
	_, err := CleanRef(name)
	return err == nil
}
