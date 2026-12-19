package bot

import (
	"encoding/base64"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

const (
	skinWidth  = 64
	skinHeight = 64
)

// defaultSkinPatch tells Bedrock clients to render the 64x64 texture on the standard humanoid model.
var defaultSkinPatch = base64.StdEncoding.EncodeToString([]byte(`{"geometry":{"default":"geometry.humanoid.custom"}}`))

// applyBotSkin populates login.ClientData with a valid 64x64 RGBA Minecraft skin.
// If data/skins/<lowercase-name>.png exists and is 64x64, it is loaded; otherwise
// a clean white skin with the Gemini 4-pointed star logo on the face is generated.
func applyBotSkin(cd *login.ClientData, botName string) {
	rgba := loadCustomSkinRGBA(botName)
	if rgba == nil {
		rgba = generateGeminiSkinRGBA()
	}
	id := "agentcraft_" + strings.ToLower(strings.TrimSpace(botName))
	if id == "agentcraft_" {
		id = "agentcraft_gemini"
	}
	cd.SkinID = id
	cd.SkinImageWidth = skinWidth
	cd.SkinImageHeight = skinHeight
	cd.SkinData = base64.StdEncoding.EncodeToString(rgba)
	cd.SkinResourcePatch = defaultSkinPatch
	cd.ArmSize = "wide"
	cd.SkinColour = "#ffffff"
	cd.TrustedSkin = true
}

func loadCustomSkinRGBA(botName string) []byte {
	name := strings.ToLower(strings.TrimSpace(botName))
	if name == "" {
		return nil
	}
	f, err := os.Open(filepath.Join("data", "skins", name+".png"))
	if err != nil {
		return nil
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil
	}
	b := img.Bounds()
	if b.Dx() != skinWidth || b.Dy() != skinHeight {
		return nil
	}
	out := make([]byte, skinWidth*skinHeight*4)
	for y := 0; y < skinHeight; y++ {
		for x := 0; x < skinWidth; x++ {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			i := (y*skinWidth + x) * 4
			out[i] = c.R
			out[i+1] = c.G
			out[i+2] = c.B
			out[i+3] = c.A
		}
	}
	return out
}

// generateGeminiSkinRGBA builds a clean all-white 64x64 RGBA Minecraft skin with
// only the 4-pointed Gemini sparkle logo centered on the front of the head.
func generateGeminiSkinRGBA() []byte {
	buf := make([]byte, skinWidth*skinHeight*4)

	setPx := func(x, y int, c color.NRGBA) {
		if x < 0 || x >= skinWidth || y < 0 || y >= skinHeight {
			return
		}
		i := (y*skinWidth + x) * 4
		buf[i] = c.R
		buf[i+1] = c.G
		buf[i+2] = c.B
		buf[i+3] = c.A
	}
	fillRect := func(x0, y0, w, h int, c color.NRGBA) {
		for y := y0; y < y0+h; y++ {
			for x := x0; x < x0+w; x++ {
				setPx(x, y, c)
			}
		}
	}

	white := color.NRGBA{255, 255, 255, 255}     // #FFFFFF base skin
	gemCyan := color.NRGBA{27, 161, 227, 255}    // #1BA1E3
	gemBlue := color.NRGBA{66, 133, 244, 255}    // #4285F4
	gemViolet := color.NRGBA{123, 97, 255, 255}  // #7B61FF
	gemPurple := color.NRGBA{155, 114, 203, 255} // #9B72CB
	gemPink := color.NRGBA{217, 101, 112, 255}   // #D96570
	softCyan := color.NRGBA{147, 213, 246, 255}  // soft anti-aliased edge
	softPurp := color.NRGBA{201, 179, 230, 255}  // soft anti-aliased edge

	// 1. HEAD base layer (all white)
	fillRect(8, 0, 16, 8, white)
	fillRect(0, 8, 32, 8, white)

	// HEAD FRONT FACE (8,8)..(15,15): centered 4-pointed Gemini logo with 1px white margin
	facePattern := [8]string{
		"........",
		"...CB...",
		"..cBVp..",
		".CBBVPM.",
		".BBVVPM.",
		"..cVPp..",
		"...PM...",
		"........",
	}
	for row := 0; row < 8; row++ {
		for col := 0; col < 8; col++ {
			var c color.NRGBA
			switch facePattern[row][col] {
			case 'C':
				c = gemCyan
			case 'B':
				c = gemBlue
			case 'V':
				c = gemViolet
			case 'P':
				c = gemPurple
			case 'M':
				c = gemPink
			case 'c':
				c = softCyan
			case 'p':
				c = softPurp
			default:
				c = white
			}
			setPx(8+col, 8+row, c)
		}
	}

	// 2. BODY base layer (all white)
	fillRect(20, 16, 16, 4, white)
	fillRect(16, 20, 24, 12, white)

	// 3. RIGHT ARM & LEFT ARM (all white)
	fillRect(44, 16, 8, 4, white)
	fillRect(40, 20, 16, 12, white)
	fillRect(36, 48, 8, 4, white)
	fillRect(32, 52, 16, 12, white)

	// 4. RIGHT LEG & LEFT LEG (all white)
	fillRect(4, 16, 8, 4, white)
	fillRect(0, 20, 16, 12, white)
	fillRect(20, 48, 8, 4, white)
	fillRect(16, 52, 16, 12, white)

	return buf
}
