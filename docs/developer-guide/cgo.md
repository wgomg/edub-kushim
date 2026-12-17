# Developer Guide — cgo and the C Wrapper Layer

This guide explains how edub-kushim wraps C libraries (MuPDF, Tesseract,
Leptonica) with cgo: the `import "C"` preamble, the static C helper layer,
memory management across the boundary, the `!cgo` stub twin, and the build
machinery that makes it all link. It is the "how to touch the C code without
breaking things" guide.

Audience: developers who need to work in `mupdf_wrapper.go`,
`tesseract_link.go`, or any file gated by `//go:build cgo`. Companion:
`ocr-pipeline.md` (what the wrappers are used for) and
`golang.md` §16 (build tags overview).

---

## Table of contents

1. [Orientation](#1-orientation)
2. [The `#cgo` preamble](#2-the-cgo-preamble)
3. [The C helper layer pattern](#3-the-c-helper-layer-pattern)
4. [Memory management across the boundary](#4-memory-management-across-the-boundary)
5. [Go types wrapping C pointers](#5-go-types-wrapping-c-pointers)
6. [The `!cgo` stub twin](#6-the-cgo-stub-twin)
7. [The `init()` factory swap](#7-the-init-factory-swap)
8. [Defense in depth: limits and stderr suppression](#8-defense-in-depth-limits-and-stderr-suppression)
9. [Build integration](#9-build-integration)
10. [Testing cgo code](#10-testing-cgo-code)
11. [Gotchas](#11-gotchas)

---

## 1. Orientation

Two binaries, two worlds:

- **`kushim`** is built with `CGO_ENABLED=1` and statically links MuPDF,
  Tesseract, and Leptonica from the `build/` tree.
- **`edub`** is built with `CGO_ENABLED=0` — pure Go. It never compiles the C
  files; it gets the stub twins instead, or talks to `kushim` over the Unix
  socket.

Files involved:

| File | Tag | Role |
|---|---|---|
| `internal/cgo/mupdf_wrapper.go` | `//go:build cgo` | the real MuPDF wrapper (`import "C"`) |
| `internal/cgo/mupdf_nocgo.go` | `//go:build !cgo` | stub twin with identical names |
| `internal/documents/ocr/tesseract_link.go` | `//go:build cgo` | static-link flags + Leptonica stderr shim |
| `internal/documents/ocr/gosseract.go`, `standalone.go`, `internal/matcher/hugot.go` | `//go:build cgo` | consumers of the wrappers |
| `build/` | — | vendored C sources, compiled by `make build-deps` |

The build rule is absolute: all `go build`/`go test` invocations go through
the Makefile, which always sets `-tags "XLA,ORT"` (from the Hugot dependency
chain) and the CGo environment; C deps must exist first (`make build-deps`).
Bare `go` commands are not supported. See `AGENTS.md`.

---

## 2. The `#cgo` preamble

The file starts with the build tag, then a **C comment block immediately
before `import "C"`** — that block IS the C code cgo compiles
(`mupdf_wrapper.go:1-173`):

```go
//go:build cgo

package adapters

/*
#cgo LDFLAGS: -L${SRCDIR}/../../../build/mupdf/local/lib -lmupdf -lmupdf-third -lm
#cgo CFLAGS: -I${SRCDIR}/../../../build/mupdf/local/include

#include <mupdf/fitz.h>
#include <mupdf/pdf.h>
#include <string.h>
#include <stdlib.h>
...
*/
import "C"
```

Two things matter about the preamble:

- **`#cgo` directives** configure the compiler/linker. `${SRCDIR}` expands to
  the directory of the `.go` file at build time — that's how the wrapper
  reaches `build/mupdf/local/lib` from `internal/cgo/`. This is why
  `make build-deps` must run first: the paths point at artifacts that don't
  exist yet otherwise.
- **The rest of the comment is ordinary C** — headers plus (crucially) helper
  functions defined here, which become callable from Go as
  `C.mupdf_new_context(...)` etc. Defining helpers in the preamble is the
  standard cgo pattern for wrapping APIs that use error callbacks or
  multiple outputs.

The Tesseract link file shows the static-link dance
(`ocr/tesseract_link.go:6-7`):

```go
#cgo LDFLAGS: -Wl,-Bstatic -L${SRCDIR}/../../../../build/tesseract/local/lib64 -L${SRCDIR}/../../../../build/leptonica/local/lib64 -L${SRCDIR}/../../../../build/libpng/local/lib64 -ltesseract -lleptonica -lpng -Wl,-Bdynamic -ldl
```

`-Wl,-Bstatic ... -ltesseract -lleptonica -lpng -Wl,-Bdynamic -ldl` — link the
three libraries **statically**, then flip back to dynamic for `-ldl`. Order
matters: libraries must follow their dependents (tesseract → leptonica →
png), and the `-Bdynamic` switch must come before `-ldl` or libdl would be
dragged in statically too.

---

## 3. The C helper layer pattern

Raw MuPDF calls are wrapped in static C functions that do three jobs:
**translate errors to a return code**, **centralize cleanup**, and **hide
C-only idioms from Go**. The canonical example (`mupdf_wrapper.go:65-98`):

```c
static int mupdf_extract_page_text(fz_context *ctx, fz_document *doc,
                                   int page_num, fz_buffer **out_buf)
{
	fz_page *page = NULL;
	fz_stext_page *stext = NULL;
	fz_device *dev = NULL;
	fz_buffer *buf = NULL;

	fz_var(page);
	fz_var(stext);
	fz_var(dev);
	fz_var(buf);

	fz_try(ctx) {
		page = fz_load_page(ctx, doc, page_num);
		stext = fz_new_stext_page(ctx, fz_bound_page(ctx, page));
		dev = fz_new_stext_device(ctx, stext, NULL);
		fz_run_page(ctx, page, dev, fz_identity, NULL);
		fz_close_device(ctx, dev);
		buf = fz_new_buffer_from_stext_page(ctx, stext);
	}
	fz_always(ctx) {
		fz_drop_device(ctx, dev);
		fz_drop_stext_page(ctx, stext);
		fz_drop_page(ctx, page);
	}
	fz_catch(ctx) {
		fz_drop_buffer(ctx, buf);
		return 1;
	}

	*out_buf = buf;
	return 0;
}
```

The pattern, consistently applied:

- **`fz_var(x)` before `fz_try`** — tells MuPDF's longjmp-based exceptions
  that `x` must be reset if a `setjmp` happens mid-assignment. Omitting it
  for a variable assigned inside the try block is undefined behavior.
- **`fz_try` / `fz_always` / `fz_catch`** — the `fz_always` block runs on
  both success and failure and drops the intermediate objects; `fz_catch`
  drops the output buffer (the only thing not yet handed to the caller) and
  returns a status code.
- **`fz_catch` never propagates C exceptions into Go** — every helper returns
  `0`/non-`0`, and the Go side turns that into a `fmt.Errorf`. This is the
  core rule: **the C boundary converts exceptions into codes; Go converts
  codes into errors.**
- The two no-context cases (`mupdf_new_context`) can't use `fz_try` (no
  context exists yet) — noted in the comment at `mupdf_wrapper.go:16`.

---

## 4. Memory management across the boundary

C memory and Go memory are separate heaps. The rules the wrapper follows:

**Input strings: `C.CString` + `defer C.free`**

```go
func (c *MuContext) OpenMuDocument(path string) (*MuDocument, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	...
	if C.mupdf_open_document(c.p, cPath, &doc) != 0 {
		return nil, fmt.Errorf("mupdf: failed to open document: %s", path)
	}
	return &MuDocument{p: doc}, nil
}
```

`C.CString` allocates a NUL-terminated C copy — it **must** be freed, always
via `defer` immediately after allocation. Passing `&ctx`-style Go pointers to
C pointers as out-parameters is fine: cgo treats them as transient, and the
buffer is C-allocated, so it falls outside the "Go pointers in C" restriction
(see gotchas).

**Output data: `C.GoBytes` copies out, then the C object is dropped**

```go
func (d *MuDocument) ExtractPageText(ctx *MuContext, pageNum int) (string, error) {
	var buf *C.fz_buffer
	if C.mupdf_extract_page_text(ctx.p, d.p, C.int(pageNum), &buf) != 0 {
		return "", fmt.Errorf("mupdf: failed to extract text from page %d", pageNum)
	}
	defer C.fz_drop_buffer(ctx.p, buf)

	data := C.GoBytes(unsafe.Pointer(buf.data), C.int(buf.len))
	return string(data), nil
}
```

The Go string is a **copy**; the C buffer is dropped right after. Never keep
a Go slice pointing into C memory.

**The pixmap lifecycle — and the leak that taught the lesson**
(`mupdf_wrapper.go:264-284`):

```go
func (d *MuDocument) RenderPage(ctx *MuContext, pageNum int, dpi float64) (width, height int, samples []byte, pixmap *Pixmap, err error) {
	...
	// Copy samples before dropping pixmap — this was the leak in go-fitz.
	samples = C.GoBytes(unsafe.Pointer(p.samples), C.int(p.w*p.h*C.int(p.n)))
	return int(w), int(h), samples, &Pixmap{p: p}, nil
}

// FreePixmap releases a pixmap returned by RenderPage. Safe to call with a
// nil pixmap.
func FreePixmap(ctx *MuContext, pixmap *Pixmap) {
	if pixmap == nil {
		return
	}
	C.fz_drop_pixmap(ctx.p, pixmap.p)
}
```

`RenderPage` returns **both** the copied `samples` (Go-owned, safe) and a
live `Pixmap` handle owning the C buffer — the caller *must* call
`FreePixmap` after it's done with the samples. The comment documents that an
earlier wrapper (go-fitz) dropped the pixmap before copying, leaking the
samples. The thumbnail pipeline uses this path and calls `FreePixmap` once the
pixmap is no longer needed.

The OCR pipeline instead uses `RenderTile`, which takes the same copy-then-drop
shape but releases the pixmap **inside** the wrapper:

```go
samples = C.GoBytes(unsafe.Pointer(p.samples), C.int(p.w*p.h*C.int(p.n)))
return samples, int(w), int(h), int(px), int(py), nil
```
(`defer C.fz_drop_pixmap(ctx.p, p)` runs before the return.) No `Pixmap` handle
crosses back to Go, so the caller owns only the sample slice.

`JoinPDFs` moves a slice of paths across and nothing else: it builds one
`C.CString` per path, frees them in a single deferred closure, and the C loop
owns every MuPDF handle it creates — destination document, per-chunk source
document, graft map — through `fz_var`/`fz_always`. Grafted streams are copied
into the destination's xref, so the destination holds the joined file's stream
bytes until `pdf_save_document` runs; the Go side receives only an error and a
failing-chunk index.

**C-allocated options with an embedded C string**
(`mupdf_wrapper.go:338-381`): `NewCleanOptions` returns a `*CleanOptions`
handle wrapping a `*C.pdf_clean_options` and allocates a `C.CString("85")`
for the JPEG quality field; `PdfCleanFile` (which receives the handle) frees
that string after the call (`mupdf_wrapper.go:301-329`). The ownership
contract is documented in the doc comment — read it before reusing the
options handle.

The one-rule summary: **every `C.CString`, `C.CBytes`, `C.malloc`, or
`fz_new_*` has exactly one owner, and the Go side frees it with `defer` or
explicitly documents who does.**

---

## 5. Go types wrapping C pointers

The Go API hides `*C.fz_context` behind typed structs
(`mupdf_wrapper.go:194-202`):

```go
type MuContext struct {
	p *C.fz_context
}

type MuDocument struct {
	p *C.fz_document
}
```

`Pixmap` and `CleanOptions` follow the same pattern
(`mupdf_wrapper.go:204-215`), keeping `*C.fz_pixmap` and
`*C.pdf_clean_options` out of every exported signature.

- Methods take the *other* handle explicitly (`d.ExtractPageText(ctx, ...)`)
  because the context outlives documents — MuPDF requires the context for
  every drop call.
- `Close` methods null the pointer after dropping
  (`mupdf_wrapper.go:286-296`) so double-close is a no-op instead of a
  double-free.
- Numeric conversions are explicit everywhere: `C.int(pageNum)`,
  `int(C.fz_count_pages(ctx.p, d.p))`, `C.float(dpi)` — Go and C `int` are
  not interchangeable.
- `RenderPage` returns five values (width, height, samples, pixmap, err) —
  an unusual signature that exists *because* of the ownership split in §4.

---

## 6. The `!cgo` stub twin

For every build without cgo, `mupdf_nocgo.go` (tag `//go:build !cgo`) provides
the **same API with stub bodies**, including empty `Pixmap` and
`CleanOptions` types so the signatures match the real build:

```go
func (d *MuDocument) RenderPage(ctx *MuContext, pageNum int, dpi float64) (width, height int, samples []byte, pixmap *Pixmap, err error) {
	return 0, 0, nil, nil, errors.New("MuPDF not available without CGo")
}
```

- The stubs must not reference C types that don't exist in a
  `CGO_ENABLED=0` build, which is why `Pixmap`/`CleanOptions` are declared in
  both files (`mupdf_nocgo.go:14-19`).
- **Callers degrade gracefully**: `countPages()` returns 0 when the stub
  errors, and ingestion is not blocked (`mupdf_nocgo.go:7-8` comment). The
  `edub` binary simply can't render or OCR; it relies on `kushim` for that.

`PageSizePixels`, `RenderTile` and `JoinPDFs` have matching stubs. The two
files must stay in sync manually — adding a method to the wrapper without the
stub breaks `CGO_ENABLED=0` builds.

---

## 7. The `init()` factory swap

The OCR factory needs to compile in both worlds. The default is a failing
function (`internal/documents/ocr/adapter.go:18-22`):

```go
// newGosseract is overridden by gosseract.go via init() when CGo is
// available. The default returns an error.
var newGosseract = func(...) (OCR, error) {
	return nil, fmt.Errorf("gosseract OCR requires CGo — rebuild with CGO_ENABLED=1 and install the Tesseract dev headers")
}
```

and the cgo-only file registers the real constructor at package load
(`ocr/gosseract.go:137-141`):

```go
func init() {
	newGosseract = func(...) (OCR, error) {
		return NewGosseract(...)
	}
}
```

Net effect: `NewOCR` compiles everywhere; it fails at *runtime* with a clear
message only if the cgo implementation was never linked in.

---

## 8. Defense in depth: limits and stderr suppression

The C layer carries safety rails that Go code can't easily enforce:

**The render cap** — page dimensions come from untrusted PDF input, so the
wrapper refuses to allocate absurd pixmaps. All three render paths
(`mupdf_render_page`, `mupdf_page_size`, `mupdf_render_tile`) derive their
device irect through `mupdf_device_bbox` and enforce the cap through
`mupdf_check_render_pixels`:

```c
static void mupdf_check_render_pixels(fz_context *ctx, fz_irect bbox)
{
	long long rw = (long long)bbox.x1 - (long long)bbox.x0;
	long long rh = (long long)bbox.y1 - (long long)bbox.y0;
	if (rw <= 0 || rh <= 0 || rw * rh > MUPDF_MAX_RENDER_PIXELS) {
		fz_throw(ctx, FZ_ERROR_GENERIC, "page dimensions exceed render limit");
	}
}
```

100 MP keeps a single RGB buffer under ~300 MB while allowing ~40×60 in
posters at 200 DPI. The page-level check runs in `mupdf_page_size`, the
bounds-only probe that measures a page before any pixmap exists; tile renders
check their intersected area as a backstop. The thumbnail path probes page 0
at the requested DPI and halves it until the probe passes, keeping the
full-page render within the same cap.

**The store cap** (`mupdf_wrapper.go:18-24`) — `fz_new_context_imp` gets a
256 MB cache store; the comment documents that `FZ_STORE_UNLIMITED` caused
~5 GB RSS on a 963-page scanned book. `MuContext.ShrinkStore()`
(`fz_shrink_store(ctx, 1)`) evicts unreferenced cached objects down to ~1% of
the cap; the OCR chunk loop calls it at every chunk boundary from the
context-owning goroutine. In-use objects are never evicted.

**stderr suppression** — MuPDF's recoverable warnings would pollute Go logs,
so the print callbacks are nulled (`mupdf_wrapper.go:25, 37-39`), and
Leptonica's stderr handler is swapped via a small C shim
(`tesseract_link.go:11-15`):

```c
static void lept_null_stderr_handler(const char *msg) { (void)msg; }

static void suppress_leptonica_stderr(void) {
	leptSetStderrHandler(lept_null_stderr_handler);
}
```

called as `C.suppress_leptonica_stderr()` from `RunStandalone`
(`ocr/standalone.go:38`). Rationale: format warnings like
`pixReadMemTiff: function not present` are recoverable and would otherwise
flood the logs (see `ocr-pipeline.md` §8 for the stderr
tolerance list).

---

## 9. Build integration

`make build-deps` compiles the C trees (`build/mupdf`, `build/tesseract`,
`build/leptonica`, `build/libpng`) into `local/` prefix dirs — exactly where
the `${SRCDIR}`-relative `-L`/`-I` flags point. The Makefile owns the CGO
split (`CGO_ENABLED=1` for kushim, `CGO_ENABLED=0` for edub) and the
`-tags "XLA,ORT"` requirement; both are documented in `AGENTS.md`. Note the
XLA/ORT tags are unrelated to these files — they come from the Hugot/ONNX
dependency chain.

If you add a new C dependency: build it into `build/<name>/local`, add the
`-L`/`-I` flags in the preamble, and make sure `make build-deps` produces
the artifacts.

---

## 10. Testing cgo code

Tests that touch the wrappers carry `//go:build cgo` and only run with the
toolchain installed:

- `internal/cgo/mupdf_wrapper_test.go` — builds minimal PDFs in memory
  **with computed xref byte offsets** (`minimalPDF` for a blank page,
  `minimalPDFPage` when a distinguishable content stream matters) to exercise
  the render-limit guard without fixture files. It also pins the probe/tile
  contracts: `PageSizePixels` agrees with `RenderPage`, `RenderTile` matches
  the corresponding sub-rectangle of a full render, clamps at page edges, and
  rejects tiles outside the page. The join contract is covered with
  filler-bearing single-page chunks: `JoinPDFs` preserves page count, order
  and sizes without leaking one chunk's stream onto another page, rejects an
  empty chunk list, and leaves no output file when a chunk is missing.
- `internal/cgo/mupdf_convert_test.go` — builds a minimal EPUB in memory to exercise
  `ConvertDocumentToPdf`: the produced PDF opens with MuPDF's default A5 layout, keeps the
  chapter text, and a failed conversion names the input without leaving an output file.
- `internal/documents/ocr/gosseract_test.go`, `downscale_test.go`,
  `tiles_test.go` — OCR stderr tolerance, image helpers, and the tiling and
  chunking geometry (`planTiles`/`coreBounds`: exact partition, budget, order,
  remainder handling, tile ceilings; `planChunks`: page-count and pixel-budget
  boundaries, lone oversized page).
- `internal/matcher/hugot_test.go` — model tests.
- `internal/ops/cli` — no `//go:build cgo` tag of its own, but the package
  only compiles with CGo because `hugot.go` imports the cgo-gated tagmatcher
  adapter. It is tested under `make test-cgo`, where it links natively; its
  tests themselves are pure Go (config handler, snippet highlighting).

`make test` runs `CGO_ENABLED=0` and therefore skips all of these
automatically. There is no mockable seam for `import "C"` — if you need to
test error paths, keep the Go side thin (thin wrappers = thin tests) and
exercise the C logic through the public Go API.

---

## 11. Gotchas

- **The `//go:build` line must be followed by a blank line** before
  `package`; a missing blank line makes the tag part of the package comment
  and both files compile → duplicate symbols.
- **`import "C"` must be standalone** — not in a parenthesized import block,
  and no other imports on the same line.
- **Never return a Go slice/string pointing into C memory.** Always
  `C.GoBytes`/`C.GoString` copy, then drop the C object. The `go-fitz` leak
  comment at `mupdf_wrapper.go:272` is the canonical cautionary tale.
- **Every `C.CString` needs its `defer C.free` immediately** — leaks are
  invisible (C heap) and don't show in Go's profiler.
- **Go pointers must not be stored in C** (cgo pointer rules). The wrappers
  only pass *C-allocated* memory to C — keep it that way. `&ctx` out-params
  are fine because cgo treats them as transient.
- **`fz_var` is mandatory** for any local assigned inside `fz_try` that is
  read after a potential longjmp; omitting it is UB that manifests as
  double-free or use-after-free on malformed PDFs.
- **Keep wrapper and stub twins in sync** — new methods on
  `mupdf_wrapper.go` break `edub` until `mupdf_nocgo.go` gains them (with
  relaxed `any` signatures).
- **`${SRCDIR}` is resolved at build time** — moving a wrapper file breaks
  the `-L`/`-I` paths silently (link errors with confusing messages).
- **Static link order matters** (`-Wl,-Bstatic ... -Wl,-Bdynamic -ldl`):
  libraries after their dependents; the `-Bdynamic` flip must precede any
  dynamic lib.
- **C warnings don't go through Go's logger** — that's why the suppression
  shims exist; if you see C stderr noise, extend the shim, don't filter it
  in Go.
- **cgo is not free**: crossing the boundary per page/word costs; batch C
  work in the helper functions (the OCR page loop renders and OCRs in bulk,
  `ocr/standalone.go`) rather than calling tiny C functions per word.

---

*Last verified against the tree: 2026-11-21. If code and doc disagree, code wins.*
