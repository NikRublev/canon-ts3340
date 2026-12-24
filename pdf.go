package main

import (
	"bytes"
	"fmt"
	"image/color"
	"image/jpeg"
)

type Page struct {
	ID   string
	JPEG []byte
	DPI  int
	W, H int
	Gray bool
}

func newPage(b []byte, dpi int) (*Page, error) {
	c, err := jpeg.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("Принтер прислал повреждённую картинку: %w", err)
	}
	return &Page{ID: randHex(8), JPEG: b, DPI: dpi, W: c.Width, H: c.Height, Gray: c.ColorModel == color.GrayModel}, nil
}

type pdfw struct {
	bytes.Buffer
	off []int
}

func (p *pdfw) obj(s string, stream []byte) {
	p.off = append(p.off, p.Len())
	fmt.Fprintf(p, "%d 0 obj\n", len(p.off))
	if stream != nil {
		fmt.Fprintf(p, "<<%s/Length %d>>\nstream\n", s, len(stream))
		p.Write(stream)
		p.WriteString("\nendstream\nendobj\n")
		return
	}
	p.WriteString(s + "\nendobj\n")
}
func (p *pdfw) finish() []byte {
	x := p.Len()
	fmt.Fprintf(p, "xref\n0 %d\n0000000000 65535 f \n", len(p.off)+1)
	for _, o := range p.off {
		fmt.Fprintf(p, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(p, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(p.off)+1, x)
	return p.Bytes()
}

// pagesPDF кладёт JPEG в PDF без пережатия.
func pagesPDF(pages []*Page) []byte {
	p := &pdfw{}
	p.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	p.obj("<</Type/Catalog/Pages 2 0 R>>", nil)
	kids := ""
	for i := range pages {
		kids += fmt.Sprintf("%d 0 R ", 3+i*3)
	}
	p.obj(fmt.Sprintf("<</Type/Pages/Count %d/Kids[%s]>>", len(pages), kids), nil)
	for i, g := range pages {
		w, h := float64(g.W)*72/float64(g.DPI), float64(g.H)*72/float64(g.DPI)
		n := 3 + i*3
		p.obj(fmt.Sprintf("<</Type/Page/Parent 2 0 R/MediaBox[0 0 %.2f %.2f]/Contents %d 0 R/Resources<</XObject<</I %d 0 R>>>>>>", w, h, n+1, n+2), nil)
		p.obj("", []byte(fmt.Sprintf("q %.2f 0 0 %.2f 0 0 cm /I Do Q", w, h)))
		cs := "/DeviceRGB"
		if g.Gray {
			cs = "/DeviceGray"
		}
		p.obj(fmt.Sprintf("/Type/XObject/Subtype/Image/Width %d/Height %d/ColorSpace%s/BitsPerComponent 8/Filter/DCTDecode", g.W, g.H, cs), g.JPEG)
	}
	return p.finish()
}

// testPDF — страница для проверки сопел: тонкие линии и плашки каждого цвета.
func testPDF() []byte {
	var c bytes.Buffer
	row := func(y float64, rgb, name string) {
		fmt.Fprintf(&c, "%s rg %s RG 0.5 w\n", rgb, rgb)
		fmt.Fprintf(&c, "50 %.1f 110 46 re f\n", y)
		for i := 0; i < 24; i++ { // лесенка: пропуск видно сразу
			x := 180 + float64(i)*15
			yy := y + float64(i%8)*6
			fmt.Fprintf(&c, "%.1f %.1f m %.1f %.1f l S\n", x, yy, x+15, yy)
		}
		fmt.Fprintf(&c, "0 g BT /F 10 Tf 50 %.1f Td (%s) Tj ET\n", y+54, name)
	}
	c.WriteString("0 g BT /F 18 Tf 50 780 Td (Canon TS3340 test page) Tj ET\n")
	row(690, "0 0 0", "Black, PG-445")
	row(600, "0 0.68 0.94", "Cyan, CL-446")
	row(510, "0.93 0 0.55", "Magenta, CL-446")
	row(420, "1 0.95 0", "Yellow, CL-446")
	c.WriteString("0 g\n")
	for i, s := range []int{6, 8, 10, 12, 16} {
		fmt.Fprintf(&c, "BT /F %d Tf 50 %d Td (The quick brown fox jumps over the lazy dog 0123456789) Tj ET\n", s, 370-i*24)
	}
	p := &pdfw{}
	p.WriteString("%PDF-1.4\n")
	p.obj("<</Type/Catalog/Pages 2 0 R>>", nil)
	p.obj("<</Type/Pages/Count 1/Kids[3 0 R]>>", nil)
	p.obj("<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]/Contents 4 0 R/Resources<</Font<</F 5 0 R>>>>>>", nil)
	p.obj("", c.Bytes())
	p.obj("<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>", nil)
	return p.finish()
}

// blackPDF — страница только чёрным: крупный текст, толстые полосы и мелкая сетка.
func blackPDF() []byte {
	var c bytes.Buffer
	c.WriteString("0 g 0 G BT /F 40 Tf 50 760 Td (BLACK PG-445) Tj ET\n")
	for i := range 5 {
		fmt.Fprintf(&c, "50 %d 495 14 re f\n", 700-i*26)
	}
	c.WriteString("0.5 w\n")
	for i := range 34 {
		fmt.Fprintf(&c, "%d 440 m %d 560 l S\n", 50+i*15, 50+i*15)
	}
	for i, s := range []int{8, 10, 12, 18, 28} {
		fmt.Fprintf(&c, "BT /F %d Tf 50 %d Td (The quick brown fox 0123456789) Tj ET\n", s, 400-i*36)
	}
	p := &pdfw{}
	p.WriteString("%PDF-1.4\n")
	p.obj("<</Type/Catalog/Pages 2 0 R>>", nil)
	p.obj("<</Type/Pages/Count 1/Kids[3 0 R]>>", nil)
	p.obj("<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]/Contents 4 0 R/Resources<</Font<</F 5 0 R>>>>>>", nil)
	p.obj("", c.Bytes())
	p.obj("<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>", nil)
	return p.finish()
}
