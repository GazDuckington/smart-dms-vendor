import http from 'node:http'
import { execFile } from 'node:child_process'
import { readFile, writeFile, unlink, mkdtemp, rmdir } from 'node:fs/promises'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { promisify } from 'node:util'
import { toMarkdownBytes, formatFromBytes, formatFromExtension } from '@firecrawl/anydoc'
import { isPdf, withPageMarkers } from './pages.mjs'
import { analyzeFigures as analyzeDocumentFigures } from './figures.mjs'

const execFileAsync = promisify(execFile)
const PORT = Number(process.env.PORT || 8082)
const MAX_BYTES = 64 * 1024 * 1024

const MIME = {
  md: 'text/markdown',
  markdown: 'text/markdown',
  docx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  html: 'text/html',
  htm: 'text/html',
  rtf: 'application/rtf',
  odt: 'application/vnd.oasis.opendocument.text',
  epub: 'application/epub+zip',
  txt: 'text/plain',
  pdf: 'application/pdf',
}

const SUPPORTED_TARGETS = new Set(['md', 'docx', 'html', 'rtf', 'odt', 'epub', 'txt', 'pdf'])

function send(res, code, body, contentType = 'application/json') {
  res.writeHead(code, {
    'Content-Type': contentType,
    'Access-Control-Allow-Origin': '*',
    'Access-Control-Allow-Headers': 'Content-Type, X-Filename, X-Target-Format',
    'Access-Control-Allow-Methods': 'GET, POST, OPTIONS',
  })
  res.end(contentType.includes('json') ? JSON.stringify(body) : body)
}

function collect(req) {
  return new Promise((resolve, reject) => {
    const chunks = []
    let size = 0
    req.on('data', (c) => {
      size += c.length
      if (size > MAX_BYTES) {
        const err = new Error('payload too large')
        err.code = 'ResourceLimit'
        req.destroy()
        reject(err)
        return
      }
      chunks.push(c)
    })
    req.on('end', () => resolve(Buffer.concat(chunks)))
    req.on('error', reject)
  })
}

// PDFs: anydoc flattens all pages into one markdown string and drops page
// boundaries. Poppler's pdftotext preserves real breaks as form feeds, which
// we rewrite into the DMS marker format. Text extraction is enough for RAG and
// keeps every page findable; we fall back to anydoc if poppler is unavailable.
async function pdfMarkedMarkdown(buf) {
  const dir = await mkdtemp(join(tmpdir(), 'pdf-'))
  const inPath = join(dir, 'input.pdf')
  await writeFile(inPath, buf)
  try {
    const { stdout } = await execFileAsync(
      'pdftotext', ['-layout', '-enc', 'UTF-8', inPath, '-'],
      { maxBuffer: MAX_BYTES * 2 },
    )
    return withPageMarkers(stdout)
  } finally {
    unlink(inPath).catch(() => {})
    rmdir(dir).catch(() => {})
  }
}

// Diagram analysis is opt-in per request: the DMS upload toggle sets the
// header, and re-indexing sets it too. Ordinary format conversions stay fast.
function wantsDiagrams(req, url) {
  const value = String(req.headers['x-analyze-diagrams'] || url.searchParams.get('analyze_diagrams') || '')
  return ['1', 'true', 'yes', 'on'].includes(value.toLowerCase())
}

// Convert text + optional figure descriptions into one Markdown document. The
// figure blocks carry page markers, so the DMS can embed them as distinct,
// citable chunks without changing the gateway conversion API.
async function toMarkdown(buf, filename, wantPageMarkers = true, analyzeDiagrams = false) {
  const format = formatFromBytes(buf) || formatFromExtension(filename)
  let markdown
  if (wantPageMarkers && isPdf(format, filename)) {
    try {
      const marked = await pdfMarkedMarkdown(buf)
      if (marked.trim()) markdown = marked
    } catch (e) {
      console.error('pdftotext failed, falling back to anydoc:', String(e.message || e))
    }
  }
  if (!markdown) markdown = await toMarkdownBytes(buf, format)

  if (wantPageMarkers && analyzeDiagrams) {
    try {
      const augmented = await analyzeDocumentFigures(buf, filename, markdown)
      if (augmented !== markdown) {
        console.log(`[figures] added diagram context for ${filename || 'upload'}`)
      }
      return augmented
    } catch (e) {
      // Diagram analysis is an enhancement: never fail a conversion because a
      // vision model or OCR binary is unavailable.
      console.error('[figures] analysis failed:', String(e?.message || e))
    }
  }
  return markdown
}

// Convert markdown bytes to target format via pandoc. For PDF we render to
// HTML first, then wkhtmltopdf produces the final PDF (avoids ~300 MB texlive).
async function pandocConvert(markdown, target) {
  const dir = await mkdtemp(join(tmpdir(), 'pandoc-'))
  const inPath = join(dir, 'input.md')
  const outPath = join(dir, 'output.' + target)
  await writeFile(inPath, markdown)

  try {
    if (target === 'pdf') {
      const htmlPath = join(dir, 'intermediate.html')
      await execFileAsync('pandoc', [
        '-f', 'markdown', '-t', 'html',
        '--standalone',
        '-o', htmlPath, inPath,
      ])
      await execFileAsync('wkhtmltopdf', [
        '--quiet', '--encoding', 'utf-8',
        htmlPath, outPath,
      ])
    } else {
      await execFileAsync('pandoc', [
        '-f', 'markdown', '-t', target === 'md' ? 'markdown' : target,
        '-o', outPath, inPath,
      ])
    }
    return await readFile(outPath)
  } finally {
    unlink(inPath).catch(() => {})
    unlink(outPath).catch(() => {})
    unlink(join(dir, 'intermediate.html')).catch(() => {})
    rmdir(dir).catch(() => {})
  }
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, `http://${req.headers.host || 'localhost'}`)

  if (req.method === 'OPTIONS') return send(res, 204, '')

  if (req.method === 'GET' && url.pathname === '/healthz') {
    return send(res, 200, { status: 'ok' })
  }

  // Original endpoint: any format -> markdown only.
  if (req.method === 'POST' && url.pathname === '/convert') {
    let buf
    try {
      buf = await collect(req)
    } catch (e) {
      return send(res, 413, { error: e.message, code: e.code || 'ResourceLimit' })
    }

    const filename =
      req.headers['x-filename'] || url.searchParams.get('filename') || ''

    const ext = (filename.split('.').pop() || '').toLowerCase()
    const isPlainText = ['txt', 'md', 'markdown'].includes(ext)
    try {
      if (isPlainText) {
        return send(res, 200, buf, 'text/markdown')
      }
      const markdown = await toMarkdown(buf, filename, true, wantsDiagrams(req, url))
      return send(res, 200, markdown, 'text/markdown')
    } catch (e) {
      const code = ((e && e.code) || 'ConvertError').toString()
      const lower = code.toLowerCase()
      const status = ['unsupported', 'encrypted', 'missingpart', 'malformed'].includes(lower)
        ? 422
        : 500
      return send(res, status, { error: String((e && e.message) || e), code })
    }
  }

  // Full conversion: any input format -> any supported target format.
  // Pipeline: input --(anydoc)--> markdown --(pandoc)--> target format.
  if (req.method === 'POST' && url.pathname === '/convert-full') {
    const target = (url.searchParams.get('format') || req.headers['x-target-format'] || '').toLowerCase().replace(/^\./, '')
    if (!target || !SUPPORTED_TARGETS.has(target)) {
      return send(res, 400, {
        error: 'missing or unsupported target format',
        supported: Array.from(SUPPORTED_TARGETS),
      })
    }

    let buf
    try {
      buf = await collect(req)
    } catch (e) {
      return send(res, 413, { error: e.message, code: e.code || 'ResourceLimit' })
    }

    const filename =
      req.headers['x-filename'] || url.searchParams.get('filename') || ''

    // Step 1: input -> markdown (via anydoc)
    let markdown
    const ext = (filename.split('.').pop() || '').toLowerCase()
    const isPlainText = ['txt', 'md', 'markdown'].includes(ext)
    if (isPlainText) {
      markdown = buf
    } else {
      try {
        const wantMarkers = target === 'md' || target === 'markdown'
        markdown = await toMarkdown(buf, filename, wantMarkers, wantsDiagrams(req, url))
      } catch (e) {
        const code = ((e && e.code) || 'ConvertError').toString()
        const lower = code.toLowerCase()
        const status = ['unsupported', 'encrypted', 'missingpart', 'malformed'].includes(lower)
          ? 422
          : 500
        return send(res, status, { error: String((e && e.message) || e), code })
      }
    }

    // If target is markdown, we're done.
    if (target === 'md' || target === 'markdown') {
      return send(res, 200, markdown, 'text/markdown')
    }

    // Step 2: markdown -> target format (via pandoc)
    try {
      const out = await pandocConvert(markdown, target)
      return send(res, 200, out, MIME[target] || 'application/octet-stream')
    } catch (e) {
      return send(res, 500, {
        error: 'pandoc conversion failed: ' + String(e.message || e),
        code: 'PandocError',
      })
    }
  }

  // List supported formats.
  if (req.method === 'GET' && url.pathname === '/formats') {
    return send(res, 200, {
      input: ['pdf', 'docx', 'xlsx', 'pptx', 'odt', 'ods', 'odp', 'rtf', 'epub', 'csv', 'md', 'txt'],
      output: Array.from(SUPPORTED_TARGETS),
    })
  }

  return send(res, 404, { error: 'not found' })
})

server.listen(PORT, () => {
  console.log(`anydoc sidecar listening on :${PORT}`)
})
