package bot

import (
	"encoding/base64"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

func TestApplyBotSkinGeneratesValidGeminiSkin(t *testing.T) {
	var cd login.ClientData
	applyBotSkin(&cd, "Gemini")

	if cd.SkinImageWidth != 64 || cd.SkinImageHeight != 64 {
		t.Fatalf("unexpected skin size %dx%d", cd.SkinImageWidth, cd.SkinImageHeight)
	}
	raw, err := base64.StdEncoding.DecodeString(cd.SkinData)
	if err != nil {
		t.Fatalf("SkinData base64 decode failed: %v", err)
	}
	if len(raw) != 64*64*4 {
		t.Fatalf("SkinData decoded len = %d, want %d", len(raw), 64*64*4)
	}
	// Check face corner (8, 8) and chest (23, 24) are pure white
	for _, pt := range [][2]int{{8, 8}, {23, 24}} {
		idx := (pt[1]*64 + pt[0]) * 4
		if raw[idx] != 255 || raw[idx+1] != 255 || raw[idx+2] != 255 || raw[idx+3] != 255 {
			t.Fatalf("pixel (%d,%d) = rgba(%d,%d,%d,%d), expected pure white",
				pt[0], pt[1], raw[idx], raw[idx+1], raw[idx+2], raw[idx+3])
		}
	}
	// Check center of face (11, 11) has colored Gemini logo pixel (not white, opaque)
	idx := (11*64 + 11) * 4
	if raw[idx+3] != 255 || (raw[idx] == 255 && raw[idx+1] == 255 && raw[idx+2] == 255) {
		t.Fatalf("face center pixel = rgba(%d,%d,%d,%d), expected colored Gemini logo",
			raw[idx], raw[idx+1], raw[idx+2], raw[idx+3])
	}
	if cd.SkinResourcePatch == "" || cd.SkinID == "" {
		t.Fatalf("missing SkinResourcePatch or SkinID")
	}
}
