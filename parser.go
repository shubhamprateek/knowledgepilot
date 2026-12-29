package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxExtract = 300000

func documentName(name string) (string, error) {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || len(name) > 160 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\") {
		return "", errors.New("invalid filename")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", errors.New("invalid filename")
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".pdf", ".docx":
		return name, nil
	}
	return "", errors.New("choose PDF, DOCX, TXT or Markdown")
}

type BoundedBuffer struct {
	bytes.Buffer
	max int
}

func (b *BoundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errors.New("extracted text exceeds limit")
	}
	return b.Buffer.Write(p)
}

type Page struct {
	Number int
	Text   string
}

func extract(ctx context.Context, name string, data []byte) ([]Page, error) {
	if len(data) == 0 || len(data) > maxUpload {
		return nil, errors.New("empty or oversized file")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var text string
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md":
		if !utf8.Valid(data) || bytes.Contains(data, []byte{0}) {
			return nil, errors.New("text file is not UTF-8")
		}
		text = string(data)
	case ".docx":
		r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, errors.New("invalid DOCX")
		}
		if len(r.File) > 1000 {
			return nil, errors.New("DOCX has too many entries")
		}
		var content *zip.File
		for _, file := range r.File {
			if file.Name == "word/document.xml" {
				if content != nil {
					return nil, errors.New("duplicate document XML")
				}
				content = file
			}
		}
		if content == nil || content.UncompressedSize64 > 2<<20 {
			return nil, errors.New("DOCX body missing or too large")
		}
		body, err := content.Open()
		if err != nil {
			return nil, errors.New("invalid DOCX body")
		}
		defer body.Close()
		dec := xml.NewDecoder(io.LimitReader(body, 2<<20+1))
		var out BoundedBuffer
		out.max = maxExtract
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			t, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, errors.New("invalid document XML")
			}
			switch e := t.(type) {
			case xml.StartElement:
				if e.Name.Local == "t" && e.Name.Space == "http://schemas.openxmlformats.org/wordprocessingml/2006/main" {
					var v string
					if err = dec.DecodeElement(&v, &e); err != nil {
						return nil, errors.New("invalid text element")
					}
					if _, err = out.Write([]byte(v)); err != nil {
						return nil, err
					}
				}
			case xml.EndElement:
				if e.Name.Local == "p" && e.Name.Space == "http://schemas.openxmlformats.org/wordprocessingml/2006/main" {
					if _, err = out.Write([]byte("\n")); err != nil {
						return nil, err
					}
				}
			}
		}
		text = out.String()
	case ".pdf":
		if !bytes.HasPrefix(data, []byte("%PDF-")) {
			return nil, errors.New("invalid PDF signature")
		}
		dir, err := os.MkdirTemp("", "kp-pdf-")
		if err != nil {
			return nil, errors.New("parser unavailable")
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "document.pdf")
		if err = os.WriteFile(path, data, 0600); err != nil {
			return nil, errors.New("parser unavailable")
		}
		// Fixed executable, fixed flags, private temporary file, no shell.
		cmd := exec.CommandContext(ctx, "pdftotext", "-layout", "-enc", "UTF-8", path, "-")
		var out BoundedBuffer
		out.max = maxExtract
		cmd.Stdout = &out
		cmd.Stderr = io.Discard
		if err = cmd.Run(); err != nil {
			return nil, errors.New("PDF text extraction failed (password-protected, malformed or oversized)")
		}
		text = out.String()
	default:
		return nil, errors.New("unsupported document")
	}
	if len(text) > maxExtract || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, errors.New("extracted text too large or invalid")
	}
	var pages []Page
	parts := strings.Split(text, "\f")
	if len(parts) > 101 {
		return nil, errors.New("document exceeds 100 pages")
	}
	for i, t := range parts {
		t = strings.TrimSpace(t)
		if t != "" {
			pages = append(pages, Page{i + 1, t})
		}
	}
	if len(pages) == 0 {
		return nil, errors.New("no extractable text; scanned PDFs need OCR")
	}
	return pages, nil
}
func chunkPages(pages []Page) ([]Chunk, error) {
	var chunks []Chunk
	const size = 900
	const overlap = 120
	for _, p := range pages {
		r := []rune(strings.TrimSpace(p.Text))
		for start := 0; start < len(r); {
			end := min(start+size, len(r))
			if end < len(r) {
				for i := end; i > start+size/2; i-- {
					if unicode.IsSpace(r[i-1]) {
						end = i
						break
					}
				}
			}
			body := strings.TrimSpace(string(r[start:end]))
			if body != "" {
				chunks = append(chunks, Chunk{Page: p.Number, Text: body})
				if len(chunks) > maxChunks {
					return nil, fmt.Errorf("document exceeds %d chunks", maxChunks)
				}
			}
			if end == len(r) {
				break
			}
			start = end - overlap
		}
	}
	if len(chunks) == 0 {
		return nil, errors.New("no chunks")
	}
	return chunks, nil
}
