package provider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"chainguard.dev/apko/pkg/apk/apk"
	ocitesting "github.com/chainguard-dev/terraform-provider-oci/testing"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The manifest is the one `oras push --artifact-type` writes for one file.
func TestNewArtifact(t *testing.T) {
	file := []byte("the file")
	anns := map[string]string{"dev.example.id": "one"}
	a, err := newArtifact(file, "app.jar", "application/vnd.example.v1", "application/vnd.example.v1+jar", anns)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(file)
	want := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.empty.v1+json","size":2,"digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"},`+
		`"layers":[{"mediaType":"application/vnd.example.v1+jar","size":8,"digest":"sha256:%s","annotations":{"org.opencontainers.image.title":"app.jar"}}],`+
		`"annotations":{"dev.example.id":"one"},"artifactType":"application/vnd.example.v1"}`, hex.EncodeToString(sum[:]))
	if string(a.raw) != want {
		t.Errorf("manifest:\n got %s\nwant %s", a.raw, want)
	}
	again, _ := newArtifact(file, "app.jar", "application/vnd.example.v1", "application/vnd.example.v1+jar", anns)
	if a.digest != again.digest {
		t.Errorf("the same inputs gave %s and then %s", a.digest, again.digest)
	}
	if _, err := newArtifact(file, "app.jar", "", "x", nil); err == nil {
		t.Error("an empty artifact type was accepted")
	}
}

func TestAccArtifactResource(t *testing.T) {
	repo, cleanup := ocitesting.SetupRepository(t, "test")
	defer cleanup()
	repostr := repo.String()
	// The package comes from a signed repository served here, so the test
	// needs no network.
	const at = "usr/share/example/app.bin"
	good := apkOf(t, "swapped-data", [2]string{at, "the file"})
	goodData := tgz(t, [2]string{at, "the file"})
	otherData := tgz(t, [2]string{at, "another file"})
	apkRepo, apkKey := apkRepository(t, map[string][]byte{
		"example-0.1.0-r0.apk":         apkOf(t, "example", [2]string{at, "the file"}),
		"swapped-data-0.1.0-r0.apk":    good,
		"swapped-package-0.1.0-r0.apk": apkOf(t, "swapped-package", [2]string{at, "the file"}),
		// Two releases of one version, for a range to resolve.
		"ranged-0.1.0-r0.apk": apkOfVersion(t, "ranged", "0.1.0-r0", [2]string{at, "the older file"}),
		"ranged-0.1.0-r1.apk": apkOfVersion(t, "ranged", "0.1.0-r1", [2]string{at, "the newer file"}),
	}, map[string][]byte{
		// The same control section over other data, and a whole other
		// package under the same name: neither is what the index names.
		"swapped-data-0.1.0-r0.apk":    append(bytes.Clone(good[:len(good)-len(goodData)]), otherData...),
		"swapped-package-0.1.0-r0.apk": apkOf(t, "swapped-package", [2]string{at, "another file"}),
	})
	// first is the ref of the artifact the first successful step publishes.
	var first string
	config := func(pkg, version, path, id string) string {
		return fmt.Sprintf(`
provider "oci" {
  extra_repositories = [%q]
  extra_keyring      = [%q]
  default_arch       = "x86_64"
}

resource "oci_artifact" "foo" {
  repo            = %q
  package_name    = %q
  package_version = %q
  path            = %q
  artifact_type   = "application/vnd.example.bundle.v1"
  media_type      = "application/vnd.example.bundle.v1+pem"
  annotations = {
    "dev.example.id" = %q
  }
}
`, apkRepo, apkKey, repostr, pkg, version, path, id)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config("example", "0.1.0-r0", "usr/share/example/no-such-file", "bundle"), ExpectError: regexp.MustCompile(`has\s+no\s+matching\s+regular\s+file`)},
			// Refused when the repository serves something the signed index does not name.
			{Config: config("swapped-data", "0.1.0-r0", at, "bundle"), ExpectError: regexp.MustCompile(`its\s+data\s+hashes\s+to`)},
			{Config: config("swapped-package", "0.1.0-r0", at, "bundle"), ExpectError: regexp.MustCompile(`its\s+control\s+section\s+hashes\s+to`)},
			{
				Config: config("example", "0.1.0-r0", "/"+at, "bundle"),
				Check: func(s *terraform.State) error {
					attrs := s.RootModule().Resources["oci_artifact.foo"].Primary.Attributes
					first = attrs["ref"]
					ref, err := name.NewDigest(attrs["ref"])
					if err != nil {
						return err
					}
					desc, err := remote.Get(ref)
					if err != nil {
						return err
					}
					var m v1.Manifest
					if err := json.Unmarshal(desc.Manifest, &m); err != nil {
						return err
					}
					if m.ArtifactType != "application/vnd.example.bundle.v1" || len(m.Layers) != 1 ||
						string(m.Layers[0].MediaType) != "application/vnd.example.bundle.v1+pem" ||
						m.Layers[0].Annotations["org.opencontainers.image.title"] != "app.bin" ||
						m.Annotations["dev.example.id"] != "bundle" || len(m.Annotations) != 1 ||
						m.Layers[0].Digest.String() != attrs["file_digest"] {
						return fmt.Errorf("unexpected manifest: %s", desc.Manifest)
					}
					if attrs["package_resolved_version"] != "0.1.0-r0" {
						return fmt.Errorf("package_resolved_version is %q, not the exact version asked for", attrs["package_resolved_version"])
					}
					layer, err := remote.Layer(ref.Context().Digest(m.Layers[0].Digest.String()))
					if err != nil {
						return err
					}
					rc, err := layer.Compressed()
					if err != nil {
						return err
					}
					defer rc.Close()
					got, err := io.ReadAll(rc)
					if err != nil {
						return err
					}
					// The layer is the file itself, not an archive of it.
					if string(got) != "the file" {
						return fmt.Errorf("the layer is %q, not the file in the package", got)
					}
					return nil
				},
			},
			{
				// A changed input is another artifact. Its ref is not
				// known when the change is planned, so the resource is
				// replaced: an update in place plans the old ref, pushes,
				// and is then refused for returning a new one.
				Config: config("example", "0.1.0-r0", at, "another"),
				// The plan itself must say replace. Without this, an update
				// in place that returned a new ref would pass the check
				// below if the outputs were also planned as unknown.
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("oci_artifact.foo", plancheck.ResourceActionReplace),
					},
				},
				Check: func(s *terraform.State) error {
					ref := s.RootModule().Resources["oci_artifact.foo"].Primary.Attributes["ref"]
					if ref == first {
						return fmt.Errorf("the ref is still %s after an annotation changed", ref)
					}
					was, err := name.NewDigest(first)
					if err != nil {
						return err
					}
					if _, err := remote.Get(was); err != nil {
						return fmt.Errorf("the artifact published first is gone: %w", err)
					}
					return nil
				},
			},
			{
				// A range resolves to the newest release in it, and the
				// state says which one the file came from.
				Config: config("ranged", "~0.1.0", at, "ranged"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("oci_artifact.foo", "package_resolved_version", "0.1.0-r1"),
					func(s *terraform.State) error {
						ref, err := name.NewDigest(s.RootModule().Resources["oci_artifact.foo"].Primary.Attributes["ref"])
						if err != nil {
							return err
						}
						img, err := remote.Image(ref)
						if err != nil {
							return err
						}
						layers, err := img.Layers()
						if err != nil || len(layers) != 1 {
							return fmt.Errorf("want 1 layer, got %d: %v", len(layers), err)
						}
						rc, err := layers[0].Compressed()
						if err != nil {
							return err
						}
						defer rc.Close()
						got, err := io.ReadAll(rc)
						if err != nil {
							return err
						}
						if string(got) != "the newer file" {
							return fmt.Errorf("the layer is %q, not the file of 0.1.0-r1", got)
						}
						return nil
					},
				),
			},
		},
	})
}

// tgz returns one gzip stream holding a tar archive of files, in order.
func tgz(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, f[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// apkOf returns version 0.1.0-r0 of an APK package holding files: a control
// section and a data section, each a gzip stream, the way apk reads them.
func apkOf(t *testing.T, pkg string, files ...[2]string) []byte {
	t.Helper()
	return apkOfVersion(t, pkg, "0.1.0-r0", files...)
}

// apkOfVersion is apkOf for another version.
func apkOfVersion(t *testing.T, pkg, version string, files ...[2]string) []byte {
	t.Helper()
	data := tgz(t, files...)
	sum := sha256.Sum256(data)
	info := fmt.Sprintf("pkgname = %s\npkgver = %s\narch = x86_64\nsize = 1\norigin = %s\npkgdesc = a test package\nurl = https://example.com\nlicense = Apache-2.0\ndatahash = %s\n",
		pkg, version, pkg, hex.EncodeToString(sum[:]))
	return append(tgz(t, [2]string{".PKGINFO", info}), data...)
}

// apkRepository serves packages as a signed APK repository for x86_64, and
// returns its URL and the URL of the key its index is signed with.
//
// swapped is what the repository serves in place of a package the index
// names, as a mirror that was tampered with would.
func apkRepository(t *testing.T, packages, swapped map[string][]byte) (string, string) {
	t.Helper()
	const keyName = "test.rsa.pub"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	served := map[string][]byte{"/" + keyName: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}

	index := &apk.APKIndex{}
	for file, b := range packages {
		p, err := apk.ParsePackage(t.Context(), bytes.NewReader(b), uint64(len(b)))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		index.Packages = append(index.Packages, p)
		served["/x86_64/"+file] = b
	}
	for file, b := range swapped {
		served["/x86_64/"+file] = b
	}
	archive, err := apk.ArchiveFromIndex(index)
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := io.ReadAll(archive)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(unsigned)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	// A signed index is the signature's gzip stream, then the index's.
	served["/x86_64/APKINDEX.tar.gz"] = append(tgz(t, [2]string{".SIGN.RSA256." + keyName, string(sig)}), unsigned...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := served[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, srv.URL + "/" + keyName
}

// The provider's package settings may come from another resource, and so be
// unknown when the plan is made.
func TestAccArtifactResourceUnknownProviderConfig(t *testing.T) {
	repo, cleanup := ocitesting.SetupRepository(t, "test")
	defer cleanup()
	const at = "usr/share/example/app.bin"
	apkRepo, apkKey := apkRepository(t, map[string][]byte{
		"example-0.1.0-r0.apk": apkOf(t, "example", [2]string{at, "the file"}),
	}, nil)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
resource "terraform_data" "settings" {
  input = {
    repository = %q
    key        = %q
    arch       = "x86_64"
  }
}

provider "oci" {
  extra_repositories = [terraform_data.settings.output.repository]
  extra_keyring      = [terraform_data.settings.output.key]
  default_arch       = terraform_data.settings.output.arch
}

resource "oci_artifact" "foo" {
  repo            = %q
  package_name    = "example"
  package_version = "0.1.0-r0"
  path            = %q
  artifact_type   = "application/vnd.example.app.v1"
  media_type      = "application/vnd.example.app.v1+bin"
}
`, apkRepo, apkKey, repo.String(), at),
			Check: resource.TestMatchResourceAttr("oci_artifact.foo", "ref", regexp.MustCompile("^"+regexp.QuoteMeta(repo.String())+"@sha256:")),
		}},
	})
}
