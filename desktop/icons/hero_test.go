// Package icons holds the hero's text art for `fetchmount --info`. These
// tests check the hero SVGs (#95), the app icon with fetchmount's name,
// which the README, the About window and `fetchmount --info` show.
package icons

import (
	"encoding/xml"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type hero struct {
	file string
	// The range of width/height the layout needs: the stacked variant sits
	// beside text and must stay close to square, the horizontal one is a
	// header.
	minAspect, maxAspect float64
}

var heroes = []hero{
	{"fetchmount-hero-stacked.svg", 0.8, 1.25},
	{"fetchmount-hero-horizontal.svg", 3, 6},
}

// Backgrounds the hero is shown on: README.md on GitHub's light and dark
// themes, and the About window under Breeze and Adwaita, light and dark.
var backgrounds = map[string]string{
	"white":         "#ffffff",
	"breeze light":  "#eff0f1",
	"adwaita light": "#fafafa",
	"github dark":   "#0d1117",
	"breeze dark":   "#2a2e32",
	"adwaita dark":  "#242424",
}

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The hero draws the app icon as it is, so the two can't drift apart.
func TestHeroDrawsTheAppIcon(t *testing.T) {
	app := read(t, "hicolor/scalable/apps/fetchmount.svg")
	m := regexp.MustCompile(`(?s)^<svg[^>]*>(.*)</svg>\s*$`).FindStringSubmatch(app)
	if m == nil {
		t.Fatal("app icon: no <svg> element")
	}
	for _, h := range heroes {
		if !strings.Contains(read(t, h.file), m[1]) {
			t.Errorf("%s does not contain the app icon's drawing", h.file)
		}
	}
}

// Outlined text: the hero must look the same whatever fonts are installed,
// and stay a single file.
func TestHeroNeedsNoFontsOrFiles(t *testing.T) {
	for _, h := range heroes {
		d := xml.NewDecoder(strings.NewReader(read(t, h.file)))
		for {
			tok, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", h.file, err)
			}
			se, ok := tok.(xml.StartElement)
			if !ok {
				continue
			}
			switch se.Name.Local {
			case "text", "tspan", "textPath", "font", "style", "image", "use":
				t.Errorf("%s: <%s>: the hero must be plain shapes", h.file, se.Name.Local)
			}
			for _, a := range se.Attr {
				if a.Name.Local == "href" || a.Name.Local == "font-family" {
					t.Errorf("%s: <%s %s>: the hero must be plain shapes", h.file, se.Name.Local, a.Name.Local)
				}
			}
		}
	}
}

func TestHeroProportions(t *testing.T) {
	for _, h := range heroes {
		m := regexp.MustCompile(`^<svg [^>]*viewBox="0 0 ([0-9.]+) ([0-9.]+)"`).FindStringSubmatch(read(t, h.file))
		if m == nil {
			t.Errorf("%s: no viewBox at the origin", h.file)
			continue
		}
		w, _ := strconv.ParseFloat(m[1], 64)
		ht, _ := strconv.ParseFloat(m[2], 64)
		if a := w / ht; a < h.minAspect || a > h.maxAspect {
			t.Errorf("%s: width/height %.2f, want %.2f..%.2f", h.file, a, h.minAspect, h.maxAspect)
		}
	}
}

// One colour for the word on light and dark backgrounds alike (Qt's SVG
// renderer has no media queries): at least 3:1, WCAG's contrast for large
// text, on each.
func TestHeroWordReadsOnLightAndDark(t *testing.T) {
	appColours := map[string]bool{"#86b6cf": true, "#2f6f8f": true, "#fff": true}
	for _, h := range heroes {
		var word []string
		for _, m := range regexp.MustCompile(`fill="(#[0-9a-fA-F]+)"`).FindAllStringSubmatch(read(t, h.file), -1) {
			if !appColours[m[1]] {
				word = append(word, m[1])
			}
		}
		if len(word) != 1 {
			t.Errorf("%s: word colours %v, want one", h.file, word)
			continue
		}
		for name, bg := range backgrounds {
			if c := contrast(word[0], bg); c < 3 {
				t.Errorf("%s: word %s on %s (%s): contrast %.2f, want 3 or more", h.file, word[0], name, bg, c)
			}
		}
	}
}

// The stacked hero as text art for `fetchmount --info` (#97), in fastfetch's
// logo format: $1 starts the cloud's colour, $2 the drive's, $3 the word's.
// The icon is drawn from the app icon at the word's width, with denser
// characters where it covers more of a cell (o for the cloud, s for the drive,
// so the two stay apart without colour). The word is FIGlet's Small and Mini
// lettering by Glenn Chappell, too small in a cell grid to draw from the SVG.
var arts = []string{"fetchmount-hero-stacked.txt", "fetchmount-hero-stacked-mini.txt"}

// As in the stacked SVG, the word's ends line up with the icon's.
func TestArtWordSpansTheIcon(t *testing.T) {
	for _, name := range arts {
		lines := strings.Split(strings.TrimRight(read(t, name), "\n"), "\n")
		blank := -1
		for i, l := range lines {
			if l == "" {
				blank = i
				break
			}
		}
		if blank < 1 || blank == len(lines)-1 {
			t.Errorf("%s: want the icon, a blank line, then the word", name)
			continue
		}
		if !strings.HasPrefix(lines[blank+1], "$3") {
			t.Errorf("%s: the word does not start with $3", name)
		}
		width := func(ls []string) (w int) {
			for _, l := range ls {
				if m := regexp.MustCompile(`\$[^123]`).FindString(l + " "); m != "" {
					t.Errorf("%s: colour marker %q, want $1, $2 or $3", name, m)
				}
				l = regexp.MustCompile(`\$[123]`).ReplaceAllString(l, "")
				w = max(w, len([]rune(l)))
			}
			return w
		}
		icon, word := width(lines[:blank]), width(lines[blank+1:])
		if icon != word {
			t.Errorf("%s: icon %d columns wide, word %d", name, icon, word)
		}
		if strings.Contains(strings.Join(lines[blank+1:], ""), "$1") || strings.Contains(strings.Join(lines[blank+1:], ""), "$2") {
			t.Errorf("%s: the word must be in $3 only", name)
		}
	}
}

// contrast is the WCAG 2 contrast ratio of two #rrggbb colours.
func contrast(a, b string) float64 {
	la, lb := luminance(a), luminance(b)
	return (math.Max(la, lb) + 0.05) / (math.Min(la, lb) + 0.05)
}

func luminance(hex string) float64 {
	v, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	if err != nil || len(hex) != 7 {
		panic("not #rrggbb: " + hex)
	}
	lin := func(c uint64) float64 {
		s := float64(c) / 255
		if s <= 0.03928 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(v>>16&0xff) + 0.7152*lin(v>>8&0xff) + 0.0722*lin(v&0xff)
}

// The colours `fetchmount --info` gives the art are the stacked hero's.
func TestArtColoursAreTheHeros(t *testing.T) {
	svg := read(t, "fetchmount-hero-stacked.svg")
	for _, c := range []string{CloudColour, DriveColour, WordColour} {
		if !strings.Contains(svg, `fill="`+c+`"`) {
			t.Errorf("%s is not one of the stacked hero's fills", c)
		}
	}
	if HeroArt != read(t, "fetchmount-hero-stacked.txt") || HeroArtMini != read(t, "fetchmount-hero-stacked-mini.txt") {
		t.Error("the embedded art is not the files'")
	}
}
