package provider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1" //nolint:gosec
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"chainguard.dev/apko/pkg/apk/apk"
	"chainguard.dev/apko/pkg/apk/expandapk"
	"chainguard.dev/apko/pkg/build"
	apkotypes "chainguard.dev/apko/pkg/build/types"
	"chainguard.dev/apko/pkg/tarfs"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
)

const (
	emptyConfigType ggcrtypes.MediaType = "application/vnd.oci.empty.v1+json"
	// maxFileBytes bounds the one file read into memory.
	maxFileBytes = 256 << 20
)

// artifact is a manifest with its two blobs. It is pushed as raw bytes so the
// digest is of exactly what newArtifact wrote.
type artifact struct {
	raw           []byte
	digest        v1.Hash
	fileDigest    v1.Hash
	config, layer v1.Layer
}

func (a *artifact) RawManifest() ([]byte, error)            { return a.raw, nil }
func (a *artifact) MediaType() (ggcrtypes.MediaType, error) { return ggcrtypes.OCIManifestSchema1, nil }

// newArtifact builds the manifest `oras push --artifact-type` writes for one
// file: an empty config and a single layer whose bytes are the file. title is
// the layer's org.opencontainers.image.title, the name a client unpacks it to.
func newArtifact(file []byte, title, artifactType, mediaType string, annotations map[string]string) (*artifact, error) {
	if artifactType == "" || mediaType == "" {
		return nil, errors.New("the artifact type and the media type must be set")
	}
	config := static.NewLayer([]byte("{}"), emptyConfigType)
	layer := static.NewLayer(file, ggcrtypes.MediaType(mediaType))
	descriptor := func(l v1.Layer, t ggcrtypes.MediaType) (v1.Descriptor, error) {
		digest, err := l.Digest()
		if err != nil {
			return v1.Descriptor{}, err
		}
		size, err := l.Size()
		return v1.Descriptor{MediaType: t, Digest: digest, Size: size}, err
	}
	configDesc, err := descriptor(config, emptyConfigType)
	if err != nil {
		return nil, err
	}
	layerDesc, err := descriptor(layer, ggcrtypes.MediaType(mediaType))
	if err != nil {
		return nil, err
	}
	layerDesc.Annotations = map[string]string{"org.opencontainers.image.title": title}
	m := v1.Manifest{
		SchemaVersion: 2,
		MediaType:     ggcrtypes.OCIManifestSchema1,
		ArtifactType:  artifactType,
		Config:        configDesc,
		Layers:        []v1.Descriptor{layerDesc},
	}
	if len(annotations) > 0 {
		m.Annotations = annotations
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	digest, _, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return &artifact{raw: raw, digest: digest, fileDigest: layerDesc.Digest, config: config, layer: layer}, nil
}

// push writes the artifact to repo and returns its reference by digest.
func (a *artifact) push(repo string, ropts []remote.Option) (name.Digest, error) {
	r, err := name.NewRepository(repo)
	if err != nil {
		return name.Digest{}, fmt.Errorf("parsing repo: %w", err)
	}
	ref := r.Digest(a.digest.String())
	for _, l := range []v1.Layer{a.config, a.layer} {
		if err := remote.WriteLayer(r, l, ropts...); err != nil {
			return name.Digest{}, fmt.Errorf("pushing %s: %w", ref, err)
		}
	}
	if err := remote.Put(ref, a, ropts...); err != nil {
		return name.Digest{}, fmt.Errorf("pushing %s: %w", ref, err)
	}
	return ref, nil
}

// apkSource is where a package is looked up and what its index is checked with.
type apkSource struct {
	repositories, keyring []string
	arch                  string
}

// apkCache is shared by every artifact resource in the provider.
var apkCache = apk.NewCache(true)

// fetchPackageFile resolves pkg in the repositories of src, checks it
// against the signed index as an apko build does, and returns the one regular file in it
// that match accepts, with its path and the version of the package it was
// resolved to. No match, or more than one, is an error.
func fetchPackageFile(ctx context.Context, src apkSource, pkg, version string, match func(string) bool) (string, []byte, string, error) {
	want := pkg
	if version != "" {
		if !strings.ContainsAny(version[:1], "=<>~") {
			version = "=" + version
		}
		want = pkg + version
	}
	arch := src.arch
	opts := []build.Option{
		build.WithImageConfiguration(apkotypes.ImageConfiguration{
			Contents: apkotypes.ImageContents{Packages: []string{want}},
		}),
		build.WithCache("", false, apkCache),
		build.WithExtraKeys(src.keyring),
		build.WithExtraRepos(src.repositories),
	}
	if arch != "" {
		opts = append(opts, build.WithArch(apkotypes.ParseArchitecture(arch)))
	}
	bc, err := build.New(ctx, tarfs.New(), opts...)
	if err != nil {
		return "", nil, "", fmt.Errorf("setting up the package lookup: %w", err)
	}
	pkgs, conflicts, err := bc.APK().ResolveWorld(ctx)
	if err != nil {
		return "", nil, "", fmt.Errorf("resolving %s: %w", want, err)
	}
	if len(conflicts) > 0 {
		return "", nil, "", fmt.Errorf("resolving %s: conflicts: %v", want, conflicts)
	}
	var found *apk.RepositoryPackage
	for _, p := range pkgs {
		if p.Name == pkg {
			found = p
			break
		}
	}
	if found == nil {
		return "", nil, "", fmt.Errorf("%s resolved to no package of that name", want)
	}
	rc, err := bc.APK().FetchPackage(ctx, found)
	if err != nil {
		return "", nil, "", fmt.Errorf("downloading %s: %w", want, err)
	}
	defer rc.Close()
	parts, err := expandapk.Split(rc)
	if err != nil {
		return "", nil, "", fmt.Errorf("reading %s: %w", want, err)
	}
	// The index is signed and names the package by the hash of its control
	// section, which in turn names the hash of its data section. Checking
	// both is what ties the file to the signature: FetchPackage returns the
	// bytes the repository served, unchecked.
	if len(parts) < 2 {
		return "", nil, "", fmt.Errorf("%s has no control section", found.Filename())
	}
	dataHash, err := checkControl(parts[len(parts)-2], found.Checksum)
	if err != nil {
		return "", nil, "", fmt.Errorf("%s: %w", found.Filename(), err)
	}
	hashed := sha256.New()
	raw := io.TeeReader(parts[len(parts)-1], hashed)
	gr, err := gzip.NewReader(raw)
	if err != nil {
		return "", nil, "", fmt.Errorf("reading %s: %w", want, err)
	}
	defer gr.Close()

	var at string
	var data []byte
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", nil, "", fmt.Errorf("reading %s: %w", want, err)
		}
		p := strings.TrimPrefix(path.Clean(hdr.Name), "/")
		if hdr.Typeflag != tar.TypeReg || !match(p) {
			continue
		}
		if at != "" {
			return "", nil, "", fmt.Errorf("%s has more than one matching file: %s and %s", found.Filename(), at, p)
		}
		if hdr.Size > maxFileBytes {
			return "", nil, "", fmt.Errorf("%s in %s is %d bytes, more than the %d allowed", p, found.Filename(), hdr.Size, maxFileBytes)
		}
		// The size is known and capped, so the file is read into one
		// buffer of that size and not one that grows.
		data = make([]byte, hdr.Size)
		if _, err := io.ReadFull(tr, data); err != nil {
			return "", nil, "", fmt.Errorf("reading %s from %s: %w", p, found.Filename(), err)
		}
		at = p
	}
	// Hash what the tar reader left unread, so the sum is of the whole section.
	if _, err := io.Copy(io.Discard, raw); err != nil {
		return "", nil, "", fmt.Errorf("reading %s: %w", want, err)
	}
	if got := hashed.Sum(nil); !bytes.Equal(got, dataHash) {
		return "", nil, "", fmt.Errorf("%s is not the package the signed index names: its data hashes to %x, its control section says %x", found.Filename(), got, dataHash)
	}
	if at == "" {
		return "", nil, "", fmt.Errorf("%s has no matching regular file", found.Filename())
	}
	return at, data, found.Version, nil
}

// checkControl reads the control section of a package, checks it against the
// checksum the signed index gives for the package, and returns the hash it
// records for the data section.
func checkControl(control io.Reader, checksum []byte) ([]byte, error) {
	const limit = 16 << 20
	b, err := io.ReadAll(io.LimitReader(control, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading the control section: %w", err)
	}
	if len(b) > limit {
		return nil, fmt.Errorf("the control section is larger than %d bytes", limit)
	}
	// apk indexes carry a SHA-1 of the control section.
	if got := sha1.Sum(b); len(checksum) == 0 || !bytes.Equal(got[:], checksum) { //nolint:gosec
		return nil, fmt.Errorf("it is not the package the signed index names: its control section hashes to %x, the index says %x", got, checksum)
	}
	gr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("reading the control section: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("the control section has no .PKGINFO: %w", err)
		}
		if hdr.Name != ".PKGINFO" {
			continue
		}
		info, err := io.ReadAll(io.LimitReader(tr, limit))
		if err != nil {
			return nil, fmt.Errorf("reading .PKGINFO: %w", err)
		}
		for line := range strings.SplitSeq(string(info), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok || strings.TrimSpace(k) != "datahash" {
				continue
			}
			sum, err := hex.DecodeString(strings.TrimSpace(v))
			if err != nil || len(sum) != sha256.Size {
				return nil, fmt.Errorf("its datahash %q is not a sha256", strings.TrimSpace(v))
			}
			return sum, nil
		}
		return nil, errors.New("its .PKGINFO has no datahash")
	}
}
