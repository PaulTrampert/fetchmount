package icons

import _ "embed"

// HeroArt and HeroArtMini are the stacked hero as text art (#95), in
// fastfetch's logo format, for `fetchmount --info`: $1 starts the cloud's
// colour (CloudColour), $2 the drive's (DriveColour) and $3 the word's
// (WordColour). The mini one is for narrower terminals.
var (
	//go:embed fetchmount-hero-stacked.txt
	HeroArt string
	//go:embed fetchmount-hero-stacked-mini.txt
	HeroArtMini string
)

// The colours the art's $1, $2 and $3 stand for: the app icon's cloud and
// drive, and the hero's word.
const (
	CloudColour = "#86b6cf"
	DriveColour = "#2f6f8f"
	WordColour  = "#3f88ad"
)
