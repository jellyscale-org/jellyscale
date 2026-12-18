package main

// buildxIndex is the image index of a two-platform build pushed with
// provenance, as the registry served it: an image for each platform and, for
// each of those, an attestation entry whose platform is unknown/unknown. The
// bytes are exact, with no final newline, so their hash is buildxIndexDigest.
const buildxIndex = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "manifests": [
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:12b28f8885bb19ab1ce1c368a51874b90565a5d979179725ffff42d0c0d7dc29",
      "size": 476,
      "platform": {
        "architecture": "amd64",
        "os": "linux"
      }
    },
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:4915380dcaa0e310914d65f915d5d6aaeffb84f79c2802f8dc2ba8ce6f3f7f66",
      "size": 476,
      "platform": {
        "architecture": "arm64",
        "os": "linux"
      }
    },
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:5971d1d3ff51c28e088ce622d9857eb8f5892011f34c371e0b87ca2f31a84b06",
      "size": 836,
      "annotations": {
        "vnd.docker.reference.digest": "sha256:12b28f8885bb19ab1ce1c368a51874b90565a5d979179725ffff42d0c0d7dc29",
        "vnd.docker.reference.type": "attestation-manifest"
      },
      "platform": {
        "architecture": "unknown",
        "os": "unknown"
      }
    },
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:b5dc06afb6b4774628a2ab01e2918446b3baf7b0ccc21c3170fcc3803fadb3a0",
      "size": 836,
      "annotations": {
        "vnd.docker.reference.digest": "sha256:4915380dcaa0e310914d65f915d5d6aaeffb84f79c2802f8dc2ba8ce6f3f7f66",
        "vnd.docker.reference.type": "attestation-manifest"
      },
      "platform": {
        "architecture": "unknown",
        "os": "unknown"
      }
    }
  ]
}`

const (
	buildxIndexDigest = "sha256:6b57f6ffb2135380f213dfbb5a6e45d8c7e81c7537b360a8c4c1a9e93a1bbb30"
	buildxAMD64Digest = "sha256:12b28f8885bb19ab1ce1c368a51874b90565a5d979179725ffff42d0c0d7dc29"
	buildxARM64Digest = "sha256:4915380dcaa0e310914d65f915d5d6aaeffb84f79c2802f8dc2ba8ce6f3f7f66"
)
