package testutil

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// CreateMinimalDocx writes a minimal valid DOCX file to the given path with the specified text content.
func CreateMinimalDocx(t testing.TB, path, content string) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create parent dir for %s: %v", path, err)
	}

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("failed to create docx: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)

	ct, err := zw.Create("[Content_Types].xml")
	if err != nil {
		t.Fatalf("failed to create [Content_Types].xml: %v", err)
	}
	if _, err := ct.Write([]byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
</Types>`)); err != nil {
		t.Fatalf("failed to write [Content_Types].xml: %v", err)
	}

	doc, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatalf("failed to create word/document.xml: %v", err)
	}
	if _, err := doc.Write([]byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>` + content + `</w:t></w:r></w:p>
  </w:body>
</w:document>`)); err != nil {
		t.Fatalf("failed to write word/document.xml: %v", err)
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close docx zip: %v", err)
	}
}

// CreateMinimalOdt writes a minimal valid ODT file to the given path with the specified text content.
func CreateMinimalOdt(t testing.TB, path, content string) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create parent dir for %s: %v", path, err)
	}

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("failed to create odt: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)

	mime, err := zw.CreateHeader(&zip.FileHeader{
		Name:   "mimetype",
		Method: zip.Store,
	})
	if err != nil {
		t.Fatalf("failed to create mimetype: %v", err)
	}
	if _, err := mime.Write([]byte("application/vnd.oasis.opendocument.text")); err != nil {
		t.Fatalf("failed to write mimetype: %v", err)
	}

	doc, err := zw.Create("content.xml")
	if err != nil {
		t.Fatalf("failed to create content.xml: %v", err)
	}
	if _, err := doc.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0">
  <office:body>
    <office:text>
      <text:p>` + content + `</text:p>
    </office:text>
  </office:body>
</office:document-content>`)); err != nil {
		t.Fatalf("failed to write content.xml: %v", err)
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close odt zip: %v", err)
	}
}

// CreateMinimalEpub writes a minimal valid DRM-free EPUB 2 book to the given path, with the specified
// text as the body of its single XHTML chapter.
func CreateMinimalEpub(t testing.TB, path, content string) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create parent dir for %s: %v", path, err)
	}

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("failed to create epub: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)

	mt, err := zw.CreateHeader(&zip.FileHeader{
		Name:   "mimetype",
		Method: zip.Store,
	})
	if err != nil {
		t.Fatalf("failed to create mimetype: %v", err)
	}
	if _, err := mt.Write([]byte("application/epub+zip")); err != nil {
		t.Fatalf("failed to write mimetype: %v", err)
	}

	entry := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("failed to create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}

	entry("META-INF/container.xml", `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`)
	entry("OEBPS/content.opf", `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="BookId">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Test Book</dc:title>
    <dc:language>en</dc:language>
    <dc:identifier id="BookId">urn:uuid:12345678-1234-1234-1234-1234567890ab</dc:identifier>
  </metadata>
  <manifest>
    <item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>
    <item id="chapter" href="chapter1.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine toc="ncx">
    <itemref idref="chapter"/>
  </spine>
</package>`)
	entry("OEBPS/toc.ncx", `<?xml version="1.0" encoding="UTF-8"?>
<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">
  <head><meta name="dtb:uid" content="urn:uuid:12345678-1234-1234-1234-1234567890ab"/></head>
  <docTitle><text>Test Book</text></docTitle>
  <navMap><navPoint id="chapter" playOrder="1"><navLabel><text>Chapter 1</text></navLabel><content src="chapter1.xhtml"/></navPoint></navMap>
</ncx>`)
	entry("OEBPS/chapter1.xhtml", `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
<head><title>Chapter 1</title></head>
<body>
<h1>Chapter One</h1>
<p>`+content+`</p>
</body>
</html>`)

	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close epub zip: %v", err)
	}
}

// TwoPagePDF returns a minimal valid two-page PDF: the first page carries the given MediaBox and, when
// firstRotation is non-zero, a /Rotate entry; the second page carries its own MediaBox. Both pages hold a
// small content stream and the xref offsets are computed, so MuPDF parses it without repair.
func TwoPagePDF(t testing.TB, firstWidth, firstHeight, secondWidth, secondHeight, firstRotation int) []byte {
	t.Helper()

	var buf bytes.Buffer
	offsets := make([]int, 7)

	buf.WriteString("%PDF-1.4\n")

	firstPage := fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Contents 4 0 R /Resources << >> >>", firstWidth, firstHeight)
	if firstRotation != 0 {
		firstPage = fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Contents 4 0 R /Rotate %d /Resources << >> >>", firstWidth, firstHeight, firstRotation)
	}
	firstStream := "q 10 10 100 100 re f\nQ"
	secondStream := "q 20 20 80 80 re f\nQ"

	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 5 0 R] /Count 2 >>",
		firstPage,
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(firstStream), firstStream),
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Contents 6 0 R /Resources << >> >>", secondWidth, secondHeight),
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(secondStream), secondStream),
	}

	for i, body := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}

	xrefOffset := buf.Len()
	buf.WriteString("xref\n0 7\n")
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	buf.WriteString("trailer\n<< /Size 7 /Root 1 0 R >>\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF", xrefOffset)

	return buf.Bytes()
}
