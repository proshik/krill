package api

import (
	"encoding/hex"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/distribution/reference"
	"github.com/proshik/krill/internal/webhook"
)

var (
	sourceName = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	sourceHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,}$`)
	repoHost   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

type SourceCoordinates struct {
	GitURL         string `json:"git_url,omitempty"`
	GitBranch      string `json:"git_branch,omitempty"`
	DockerfilePath string `json:"dockerfile_path,omitempty"`
	Image          string `json:"image,omitempty"`
	Tag            string `json:"tag,omitempty"`
}

type sourceRequest struct {
	SourceCoordinates
	app, kind, expected, name, domain string
	env                               int64
	port                              int32
}

// A selector in the path and one in the body are never interchangeable.
func decodeSource(ref string, envID int64, raw []byte, create, read bool) (sourceRequest, error) {
	in := sourceRequest{app: ref, env: envID}
	bad := Invalid("invalid source request")
	var confirm bool
	var env *int64
	var app *string
	fields := map[string]any{}
	if create {
		if envID == 0 {
			fields["environment_id"] = &env
		}
		fields["name"], fields["domain"], fields["port"] = &in.name, &in.domain, &in.port
		in.kind = "dockerfile"
	} else {
		if ref == "" {
			fields["app"] = &app
		}
		if !read {
			fields["source_type"], fields["expected_revision"] = &in.kind, &in.expected
			fields["image"], fields["tag"] = &in.Image, &in.Tag
		}
	}
	if !read {
		fields["confirm"] = &confirm
		fields["git_url"], fields["git_branch"], fields["dockerfile_path"] = &in.GitURL, &in.GitBranch, &in.DockerfilePath
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) {
		return in, bad
	}
	if env != nil {
		in.env = *env
	}
	if app != nil {
		in.app = *app
	}
	if read {
		return in, nil
	}
	if !confirm {
		return in, Invalid("source writes require confirm:true")
	}
	if create {
		in.domain = strings.ToLower(strings.TrimSpace(in.domain))
		if in.env <= 0 || !sourceName.MatchString(in.name) || in.port < 1 || in.port > 65535 ||
			len(in.domain) > 253 || !sourceHost.MatchString(in.domain) {
			return in, Invalid("expected a positive environment id, app slug, port 1..65535 and primary host")
		}
	} else if _, err := hex.DecodeString(in.expected); len(in.expected) != 64 || err != nil {
		return in, Invalid("expected_revision must be the revision from the source read")
	}
	present := func(key string) bool { _, omitted := fields[key]; return !omitted }
	switch in.kind {
	case "dockerfile":
		if !create && (present("tag") || present("image")) || !validGitSourceURL(in.GitURL) || !validGitBranch(in.GitBranch) || !validDockerfile(in.DockerfilePath) {
			return in, Invalid("expected a credential-free HTTPS repository, Git branch and relative Dockerfile path")
		}
	case "image":
		if present("git_url") || present("git_branch") || present("dockerfile_path") || imageRepository(in.Image) == "" || !validSourceTag(in.Tag) {
			return in, Invalid("expected an image repository without a tag or digest and a separate bare tag")
		}
	default:
		return in, Invalid("source_type must be dockerfile or image")
	}
	return in, nil
}

func validGitSourceURL(raw string) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, "?#%@\\") || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		strings.HasSuffix(u.Host, ":") || !relativeSourcePath(strings.TrimPrefix(u.Path, "/")) {
		return false
	}
	if p := u.Port(); p != "" {
		if v, err := strconv.ParseUint(p, 10, 16); err != nil || v == 0 {
			return false
		}
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return true
	}
	if strings.HasPrefix(u.Host, "[") || len(host) > 253 {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if !repoHost.MatchString(part) {
			return false
		}
	}
	return true
}

func relativeSourcePath(value string) bool {
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validGitBranch(branch string) bool {
	if len(branch) > 255 || branch == "HEAD" || branch == "@" || strings.HasPrefix(branch, "-") || strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.ContainsAny(branch, " ~^:?*[\\") ||
		strings.IndexFunc(branch, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 || !relativeSourcePath(branch) {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func validDockerfile(value string) bool {
	return len(value) <= 1024 && relativeSourcePath(value) && !strings.HasPrefix(value, "-") && !strings.ContainsAny(value, "\\:") &&
		strings.IndexFunc(value, unicode.IsControl) < 0 && strings.TrimSpace(value) == value
}

func validSourceTag(tag string) bool {
	return webhook.ValidTag(tag) && tag[0] != '-' && tag[0] != '.'
}

func imageRepository(image string) string {
	if len(image) > 255 {
		return ""
	}
	n, err := reference.ParseNormalizedNamed(image)
	if err != nil || !reference.IsNameOnly(n) {
		return ""
	}
	return n.Name()
}
