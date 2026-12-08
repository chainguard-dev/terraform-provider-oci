provider "oci" {
  extra_repositories = ["https://packages.wolfi.dev/os"]
  extra_keyring      = ["https://packages.wolfi.dev/os/wolfi-signing.rsa.pub"]
}

# Publish the CA bundle in a package as an artifact of its own.
resource "oci_artifact" "bundle" {
  repo = "registry.example.com/bundles/ca"

  package_name    = "ca-certificates-bundle"
  package_version = "20241121-r1"
  path            = "etc/ssl/certs/ca-certificates.crt"

  artifact_type = "application/vnd.example.bundle.v1"
  media_type    = "application/vnd.example.bundle.v1+pem"
}

# Tag it once it is pushed.
resource "oci_tag" "bundle" {
  digest_ref = oci_artifact.bundle.ref
  tag        = "latest"
}
