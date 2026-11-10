package docker

import (
	"testing"
	"time"

	"github.com/moby/moby/api/types/image"
)

// The image of a Headscale that moves with the panel is loaded on the target when the move
// is prepared and used only after the switch. Loaded by its ID it has no name, no container
// and an old build date: cleanup would remove it. Under the move's name it is kept.
func TestCleanupKeepsAPanelMovesHeadscaleImage(t *testing.T) {
	old := time.Now().Add(-90 * 24 * time.Hour).Unix()
	cutoff := time.Now().Add(-recentImage).Unix()
	none := map[string]bool{}
	if !prunable(image.Summary{ID: "sha256:headscale", Created: old}, none, cutoff, none) {
		t.Fatal("an unused, unnamed old image is what cleanup removes")
	}
	if prunable(image.Summary{ID: "sha256:headscale", Created: old, RepoTags: []string{panelMoveImageRepo + ":pmv_1"}}, none, cutoff, none) {
		t.Fatal("cleanup would remove the image a panel move loaded for Headscale")
	}
	if !prunable(image.Summary{ID: "sha256:other", Created: old, RepoTags: []string{"berth-panel-move/headscale-like:x"}}, none, cutoff, none) {
		t.Fatal("another repository is not the move's")
	}
}
