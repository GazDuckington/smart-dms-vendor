// Diagram/figure analysis for the DMS ingestion pipeline.
//
// Text-only conversion silently drops flowcharts, charts, scans and images.
// This module produces small, page-labelled Markdown blocks that describe
// those figures. The blocks are appended to the converted document, so the
// existing DMS chunker/embedder/RAG path needs no new API or schema.

import { execFile } from 'node:child_process'
import { readFile, readdir, writeFile, mkdtemp, rm } from 'node:fs/promises'
import { basename, join, posix } from 'node:path'
import { tmpdir } from 'node:os'
import { promisify } from 'node:util'

const execFileAsync = promisify(execFile)

export const FIGURE_START_PREFIX = '<!-- dms:figure '
export const FIGURE_END = '<!-- /dms:figure -->'

const FIGURE_CUE = /\b(figure|fig\.?|diagram|flow\s*chart|flowchart|workflow|chart|graph|gambar|bagan|grafik|proses|diagram alir)\b/i
const IMAGE_EXT = /\.(png|jpe?g|gif|bmp|webp|tiff?)$/i

function envNumber(name, fallback) {
  const n = Number(process.env[name])
  return Number.isFinite(n) && n > 0 ? n : fallback
}

export function figureOptions(overrides = {}) {
  return {
    maxFigures: envNumber('MAX_FIGURES', 8),
    maxPageRenders: envNumber('MAX_PAGE_RENDERS', 5),
    minPixels: envNumber('MIN_FIGURE_PIXELS', 96),
    minBytes: envNumber('MIN_FIGURE_BYTES', 4096),
    ocrLanguages: process.env.OCR_LANGUAGES || 'eng+ind',
    visionModel: process.env.VISION_MODEL || 'qwen3-vl:2b-instruct',
    ollamaURL: process.env.OLLAMA_BASE_URL || 'http://ollama:11434',
    ocrTimeoutMs: envNumber('OCR_TIMEOUT_MS', 15000),
    visionTimeoutMs: envNumber('VISION_TIMEOUT_MS', 20000),
    ...overrides,
  }
}

function clean(text) {
  return String(text ?? '')
    .replace(/\r\n/g, '\n')
    .replace(/\u0000/g, '')
    .replace(/[ \t]+\n/g, '\n')
    .replace(/\n{3,}/g, '\n\n')
    .trim()
}

function clip(text, max) {
  const value = clean(text)
  return value.length > max ? value.slice(0, max) + '…' : value
}

function sourceName(value) {
  return String(value || 'figure').replace(/[^a-z0-9_.-]+/gi, '-').toLowerCase()
}

/** Render one figure block. The markers survive page splitting and chunking. */
export function figureBlock(page, source, description, ocrText = '') {
  const described = clip(description, 1200)
  const ocr = clip(ocrText, 1200)
  if (!described && !ocr) return ''
  const lines = [
    `${FIGURE_START_PREFIX}page=${Math.max(1, Number(page) || 1)} source=${sourceName(source)} -->`,
  ]
  if (described) lines.push(`[Diagram description] ${described}`)
  if (ocr) lines.push(`[Text visible in diagram] ${ocr}`)
  lines.push(FIGURE_END)
  return lines.join('\n')
}

/** Insert figure blocks at the end of their logical page. */
export function appendFigureBlocks(markdown, blocks) {
  const usable = (blocks || []).filter(Boolean)
  if (!usable.length) return String(markdown ?? '')

  const byPage = new Map()
  for (const block of usable) {
    const match = block.match(/<!-- dms:figure page=(\d+)/)
    const page = Number(match?.[1]) || 1
    if (!byPage.has(page)) byPage.set(page, [])
    byPage.get(page).push(block)
  }

  const out = []
  // Start at 0 so the first page marker does not flush page 1's blocks before
  // the marker that introduces that page.
  let current = 0
  let flushed = false
  const flush = () => {
    const pending = current > 0 ? byPage.get(current) : null
    if (pending && !flushed) out.push('', ...pending, '')
    flushed = true
  }

  for (const line of String(markdown ?? '').replace(/\r\n/g, '\n').split('\n')) {
    const match = line.trim().match(/^<!-- dms:page=(\d+) -->$/)
    if (match) {
      flush()
      out.push(line)
      current = Number(match[1]) || current
      flushed = false
      continue
    }
    out.push(line)
  }
  flush()
  return clean(out.join('\n'))
}

/** Map logical page number -> page text from the sidecar's page markers. */
export function markedPageMap(markdown) {
  const pages = new Map()
  let current = 1
  let buf = []
  const save = () => {
    const text = clean(buf.join('\n'))
    if (text && !pages.has(current)) pages.set(current, text)
    buf = []
  }
  for (const line of String(markdown ?? '').replace(/\r\n/g, '\n').split('\n')) {
    const match = line.trim().match(/^<!-- dms:page=(\d+) -->$/)
    if (match) {
      save()
      current = Number(match[1]) || current
      continue
    }
    buf.push(line)
  }
  save()
  return pages
}

function decodeXml(value) {
  return clean(String(value ?? '')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&apos;/g, "'")
    .replace(/&#(\d+);/g, (_, code) => String.fromCharCode(Number(code)))
    .replace(/&amp;/g, '&'))
}

function tagBlocks(xml, tag) {
  const open = new RegExp(`<${tag}(?:\\s[^>]*)?>`, 'g')
  const close = `</${tag}>`
  const out = []
  for (const match of xml.matchAll(open)) {
    const start = match.index + match[0].length
    const end = xml.indexOf(close, start)
    if (end >= 0) out.push(xml.slice(start, end))
  }
  return out
}

function tagValues(xml, tag) {
  return tagBlocks(xml, tag).map(v => decodeXml(v)).filter(Boolean)
}

/** Convert OOXML chart XML into a compact, citable label/value summary. */
export function chartSeriesText(xml) {
  const source = String(xml ?? '')
  const series = tagBlocks(source, 'c:ser')
  const lines = series.map(ser => {
    // c:tx wraps c:v/a:t runs; decode the inner tags rather than the wrapper
    // so the emitted text never contains raw XML.
    const tx = tagBlocks(ser, 'c:tx').join(' ')
    const title = tagValues(tx, 'c:v')[0] || tagValues(tx, 'a:t')[0] || ''
    const cats = tagValues(tagBlocks(ser, 'c:cat').join(' '), 'c:v')
    const vals = tagValues(tagBlocks(ser, 'c:val').join(' '), 'c:v')
    const parts = []
    if (title) parts.push(title)
    if (cats.length) parts.push('categories: ' + cats.slice(0, 30).join(', '))
    if (vals.length) parts.push('values: ' + vals.slice(0, 30).join(', '))
    return parts.join(' — ')
  }).filter(Boolean)
  if (!lines.length) {
    const values = tagValues(source, 'c:v')
    if (!values.length) return ''
    lines.push(values.slice(0, 60).join(', '))
  }
  return clip('Chart: ' + lines.join('; '), 1600)
}

/** SmartArt stores its visible labels as <a:t> runs in diagrams/dataN.xml. */
export function smartArtText(xml) {
  const values = tagBlocks(String(xml ?? ''), 'a:t').map(v => decodeXml(v)).filter(Boolean)
  if (!values.length) return ''
  return clip('SmartArt: ' + values.join(' → '), 1600)
}

async function ocrImage(image, opts) {
  let dir
  try {
    dir = await mkdtemp(join(tmpdir(), 'dms-ocr-'))
    const path = join(dir, 'image.png')
    await writeFile(path, image)
    const { stdout } = await execFileAsync(
      'tesseract', [path, 'stdout', '-l', opts.ocrLanguages, '--psm', '11'],
      { timeout: opts.ocrTimeoutMs, maxBuffer: 1024 * 1024 },
    )
    return clip(stdout, 1200)
  } catch (err) {
    console.error('[figures] OCR failed:', String(err?.message || err))
    return ''
  } finally {
    if (dir) await rm(dir, { recursive: true, force: true }).catch(() => {})
  }
}

async function visionCaption(image, opts) {
  if (!opts.visionModel) return ''
  try {
    const response = await fetch(`${String(opts.ollamaURL).replace(/\/$/, '')}/api/generate`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        model: opts.visionModel,
        prompt: 'Describe this figure from a business document for text search. State the diagram type, the labelled entities, the relationships/arrows/decisions, and any visible numbers. Do not guess anything that is not visible. Answer in English in at most 120 words.',
        images: [image.toString('base64')],
        stream: false,
        options: { temperature: 0, num_predict: 180 },
      }),
      signal: AbortSignal.timeout(opts.visionTimeoutMs),
    })
    if (!response.ok) throw new Error(`vision model HTTP ${response.status}`)
    const data = await response.json()
    return clip(data?.response, 1200)
  } catch (err) {
    console.error('[figures] vision caption failed:', String(err?.message || err))
    return ''
  }
}

async function describeImage(image, page, source, opts) {
  const [description, ocr] = await Promise.all([
    visionCaption(image, opts),
    ocrImage(image, opts),
  ])
  const block = figureBlock(page, source, description, ocr)
  return block || null
}

function parsePdfImageList(stdout) {
  const rows = []
  for (const line of String(stdout || '').split('\n')) {
    const parts = line.trim().split(/\s+/)
    if (parts.length < 6) continue
    const page = Number(parts[0])
    const width = Number(parts[3])
    const height = Number(parts[4])
    if (!Number.isInteger(page) || !Number.isFinite(width) || !Number.isFinite(height)) continue
    rows.push({ page, width, height })
  }
  return rows
}

function pdfCandidatePages(markdown, max) {
  // Prefer pages that explicitly mention figures and sparse (often scanned)
  // pages, then fall back to text-rich pages: vector diagrams can be drawn
  // entirely from paths with no embedded image and no caption.
  const ranked = [...markedPageMap(markdown).entries()].map(([page, text]) => {
    const words = text.split(/\s+/).filter(Boolean).length
    const priority = FIGURE_CUE.test(text) ? 0 : words < 90 ? 1 : words < 250 ? 2 : 3
    return { page, priority }
  })
  return ranked
    .sort((a, b) => a.priority - b.priority || a.page - b.page)
    .slice(0, max)
    .map(item => item.page)
}

/** Extract embedded raster images and text-poor/vector-heavy PDF pages. */
export async function pdfFigureBlocks(buf, markdown, options = {}) {
  const opts = figureOptions(options)
  const dir = await mkdtemp(join(tmpdir(), 'dms-pdf-'))
  const input = join(dir, 'input.pdf')
  await writeFile(input, buf)
  const blocks = []

  try {
    let listed = ''
    try {
      ({ stdout: listed } = await execFileAsync('pdfimages', ['-list', input],
        { timeout: opts.ocrTimeoutMs, maxBuffer: 4 * 1024 * 1024 }))
    } catch (err) {
      console.error('[figures] pdfimages -list failed:', String(err?.message || err))
    }

    const byPage = new Map()
    for (const row of parsePdfImageList(listed)) {
      if (row.width < opts.minPixels || row.height < opts.minPixels) continue
      if (!byPage.has(row.page)) byPage.set(row.page, [])
      byPage.get(row.page).push(row)
    }

    // Embedded images first, then rendered pages for scans/vector diagrams.
    const embeddedPages = [...byPage.keys()].sort((a, b) => a - b)
    const renderPages = pdfCandidatePages(markdown, opts.maxPageRenders)
    const renderSet = new Set(renderPages.filter(p => !embeddedPages.includes(p)))
    const slots = []
    for (const page of embeddedPages) {
      byPage.get(page).slice(0, 3).forEach((_, slot) => slots.push({ kind: 'embedded', page, slot }))
    }
    for (const page of renderSet) slots.push({ kind: 'rendered', page })
    for (const slot of slots.slice(0, opts.maxFigures)) {
      try {
        let image
        if (slot.kind === 'embedded') {
          const prefix = join(dir, `img-${slot.page}`)
          await execFileAsync('pdfimages', [
            '-f', String(slot.page), '-l', String(slot.page), '-png', input, prefix,
          ], { timeout: opts.visionTimeoutMs, maxBuffer: 1024 * 1024 })
          const base = basename(prefix)
          const files = (await readdir(dir))
            .filter(name => name.startsWith(base + '-') && name.endsWith('.png'))
            .sort()
          const file = files[slot.slot]
          if (!file) continue
          image = await readFile(join(dir, file))
        } else {
          const prefix = join(dir, `page-${slot.page}`)
          await execFileAsync('pdftoppm', [
            '-f', String(slot.page), '-l', String(slot.page), '-r', '110',
            '-png', '-singlefile', input, prefix,
          ], { timeout: opts.visionTimeoutMs, maxBuffer: 1024 * 1024 })
          image = await readFile(`${prefix}.png`)
        }
        if (!image || image.length < opts.minBytes) continue
        const source = slot.kind === 'embedded' ? 'pdf-image' : 'pdf-page'
        const block = await describeImage(image, slot.page, source, opts)
        if (block) blocks.push(block)
      } catch (err) {
        console.error(`[figures] PDF page ${slot.page} (${slot.kind}) failed:`, String(err?.message || err))
      }
    }
    return blocks
  } finally {
    await rm(dir, { recursive: true, force: true }).catch(() => {})
  }
}

async function unzipBytes(zip, entry, opts) {
  const { stdout } = await execFileAsync('unzip', ['-p', zip, entry], {
    timeout: opts.visionTimeoutMs,
    maxBuffer: 32 * 1024 * 1024,
    encoding: 'buffer',
  })
  return stdout
}

async function unzipText(zip, entry, opts) {
  return (await unzipBytes(zip, entry, opts)).toString('utf8')
}

async function relationships(zip, entries, opts) {
  const map = new Map()
  for (const entry of entries) {
    const match = entry.match(/^ppt\/slides\/_rels\/slide(\d+)\.xml\.rels$/)
    if (!match) continue
    const slide = Number(match[1])
    const xml = await unzipText(zip, entry, opts).catch(() => '')
    for (const target of xml.matchAll(/Target="([^"]+)"/g)) {
      const resolved = posix.normalize(posix.join('ppt/slides', decodeXml(target[1])))
      if (!map.has(resolved)) map.set(resolved, slide)
    }
  }
  return map
}

/** Extract OOXML charts, SmartArt labels and embedded media from Office files. */
export async function officeFigureBlocks(buf, filename, options = {}) {
  const opts = figureOptions(options)
  const ext = String(filename).split('.').pop()?.toLowerCase()
  if (!['docx', 'pptx', 'xlsx'].includes(ext)) return []

  const dir = await mkdtemp(join(tmpdir(), 'dms-office-'))
  const zip = join(dir, 'input.' + ext)
  await writeFile(zip, buf)
  const blocks = []

  try {
    const { stdout: listing } = await execFileAsync('unzip', ['-Z1', zip],
      { timeout: opts.visionTimeoutMs, maxBuffer: 8 * 1024 * 1024 })
    const entries = String(listing).split('\n').map(s => s.trim()).filter(Boolean)
    const rels = ext === 'pptx' ? await relationships(zip, entries, opts) : new Map()
    const pageOf = entry => rels.get(entry) || 1
    const room = () => opts.maxFigures - blocks.length

    const charts = entries
      .filter(entry => /(^|\/)(charts?|diagrams)\/chart\d+\.xml$/i.test(entry))
      .slice(0, room())
    for (const entry of charts) {
      const text = chartSeriesText(await unzipText(zip, entry, opts).catch(() => ''))
      if (text) blocks.push(figureBlock(pageOf(entry), 'office-chart', text))
    }

    const smartArts = entries
      .filter(entry => /ppt\/diagrams\/data\d+\.xml$/i.test(entry))
      .slice(0, room())
    for (const entry of smartArts) {
      const text = smartArtText(await unzipText(zip, entry, opts).catch(() => ''))
      if (text) blocks.push(figureBlock(pageOf(entry), 'smartart', text))
    }

    const media = entries
      .filter(entry => /(^|\/)media\//i.test(entry) && IMAGE_EXT.test(entry))
      .slice(0, room())
    for (const entry of media) {
      try {
        const image = await unzipBytes(zip, entry, opts)
        if (!image || image.length < opts.minBytes) continue
        const block = await describeImage(image, pageOf(entry), 'office-image', opts)
        if (block) blocks.push(block)
      } catch (err) {
        console.error(`[figures] office media ${entry} failed:`, String(err?.message || err))
      }
    }
    return blocks
  } finally {
    await rm(dir, { recursive: true, force: true }).catch(() => {})
  }
}

/** Top-level entry used by the converter when diagram analysis is requested. */
export async function analyzeFigures(buf, filename, markdown, options = {}) {
  const opts = figureOptions(options)
  let blocks = []
  if (isPdfName(filename)) {
    blocks = await pdfFigureBlocks(buf, markdown, opts)
  } else {
    blocks = await officeFigureBlocks(buf, filename, opts)
  }
  return appendFigureBlocks(markdown, blocks)
}

function isPdfName(filename) {
  return /\.pdf$/i.test(String(filename || ''))
}
