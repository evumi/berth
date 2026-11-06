package duckdb

import "slices"

// Images reviewed before images declared their writer protocol in the dev.berth.duckdb.writer
// label (Evumi 0.2.10 to 0.2.23). Services already running them keep deploying exactly as they
// did: the panel trusts these digests with the analytics entrypoint instead of the label. The
// list is frozen; every other image, later releases of the same app included, needs the label.
// Delete this file once no service runs one of these digests.
var (
	legacyCommand = []string{"bun", "--smol", "run", "apps/analytics/src/index.ts"}

	legacyHandoffImages = []string{
		"ghcr.io/evumi/evumi@sha256:ba23a68a5283a8bb5d32221b5c0e4f9afbc8b5d1e2d88a1688983c2e4ae00f60", // 0.2.10
		"ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b", // 0.2.12-object-storage
		"ghcr.io/evumi/evumi@sha256:58b2cd3ac2031421fe653bc5ba35cac9e104121d01e1bc42180697bc63ce999b", // 0.2.21
		"ghcr.io/evumi/evumi@sha256:aaac8daeee00151e5583b68b6a2ea53896299264855be61613137cc642df2ee2", // 0.2.21-object-storage
		"ghcr.io/evumi/evumi@sha256:a07686d70576e582cf26980eaaa3658670cf5605804f0629fba5df40ad32184d", // 0.2.22
		"ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4", // 0.2.22-object-storage
		"ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2", // 0.2.23
		"ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af", // 0.2.23-object-storage
	}
	legacyLeaseImages = []string{
		"ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4", // 0.2.22-object-storage
		"ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af", // 0.2.23-object-storage
	}
	// These releases read their own address from legacyHostKey, not InstanceHostKey.
	legacyHostImages = []string{
		"ghcr.io/evumi/evumi@sha256:a07686d70576e582cf26980eaaa3658670cf5605804f0629fba5df40ad32184d", // 0.2.22
		"ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4", // 0.2.22-object-storage
		"ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2", // 0.2.23
		"ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af", // 0.2.23-object-storage
	}
)

const legacyHostKey = "EVUMI_HANDOFF_HOST"

// LegacyWriter reports whether image with command was reviewed to implement writer before
// images carried the label; the agent is then not asked to check the label.
func LegacyWriter(image string, command []string, writer string) bool {
	if !slices.Equal(command, legacyCommand) {
		return false
	}
	switch writer {
	case WriterHandoff:
		return slices.Contains(legacyHandoffImages, image)
	case WriterLease:
		return slices.Contains(legacyLeaseImages, image)
	}
	return false
}

// InstanceHostKeys are the variables an instance of image gets its own address in.
func InstanceHostKeys(image string) []string {
	if slices.Contains(legacyHostImages, image) {
		return []string{InstanceHostKey, legacyHostKey}
	}
	return []string{InstanceHostKey}
}
