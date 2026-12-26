package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"golang.org/x/mod/semver"
)

const requirementsAsset = "requirements.json"

var ErrInstallerRequired = errors.New("selfupdate: update requires re-running install.sh")

// Requirements records the last release that needed a host change. Later
// releases carry the same boundary, not a flag that would block every update.
type Requirements struct {
	InstallerSince string `json:"installer_since"`
	Reason         string `json:"reason"`
	ReasonRU       string `json:"reason_ru"`
}

// InstallError checks one snapshot: a failed refresh leaves Latest visible,
// but that cached tag no longer authorizes a binary swap.
func (st CheckState) InstallError(current, tag string) error {
	if !ValidTag(tag) {
		return ErrInvalidTag
	}
	if st.Err != nil {
		return ErrCheckFailed
	}
	if st.Latest.Tag != tag {
		return ErrNotLatest
	}
	if !Newer(current, tag) {
		return ErrNotNewer
	}
	if Newer(current, st.Latest.Requirements.InstallerSince) {
		return ErrInstallerRequired
	}
	return nil
}

// A manual or periodic check can finish while the job reads the assets.
// Keep its result, but never let it override a refusal from the job's own listing.
func (c *Checker) applyRecheck(checked CheckState, req Requirements, err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.revision == checked.revision {
		c.state.revision++
		c.state.Err = err
		if err == nil {
			c.state.Latest.Requirements = req
		}
	}
	if err != nil {
		return err
	}
	if Newer(c.current, req.InstallerSince) {
		return ErrInstallerRequired
	}
	return c.state.InstallError(c.current, checked.Latest.Tag)
}

type releaseAssets struct {
	client           *http.Client
	baseURL, current string
}

func (a releaseAssets) metadata(ctx context.Context, tag string) (map[string]string, Requirements, error) {
	data, err := a.read(ctx, "checksums.txt", maxChecksumsBytes)
	if err != nil {
		return nil, Requirements{}, err
	}
	sums, err := parseChecksums(data)
	if err != nil {
		return nil, Requirements{}, err
	}
	want, listed := sums[requirementsAsset]
	data, err = a.read(ctx, requirementsAsset, 4096)
	if !listed && errors.Is(err, errAssetMissing) {
		return sums, Requirements{}, nil
	}
	if err != nil {
		return nil, Requirements{}, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != want {
		return nil, Requirements{}, errors.New("missing or mismatched checksum for requirements.json")
	}
	var req Requirements
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !utf8.Valid(data) || dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF ||
		!ValidTag(req.InstallerSince) || !semver.IsValid(req.InstallerSince) || semver.Compare(req.InstallerSince, tag) > 0 ||
		strings.TrimSpace(req.Reason) == "" || strings.TrimSpace(req.ReasonRU) == "" {
		return nil, Requirements{}, errors.New("invalid requirements.json")
	}
	return sums, req, nil
}

func (a releaseAssets) read(ctx context.Context, name string, limit int64) ([]byte, error) {
	resp, err := a.get(ctx, name)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	return data, nil
}
