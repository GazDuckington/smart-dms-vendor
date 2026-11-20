// PDF page markers for the DMS indexer.
//
// anydoc flattens PDF pages into one markdown string with no usable boundary.
// Poppler's pdftotext keeps real page breaks as form feeds (`\f`), so we use it
// for PDFs and rewrite those breaks into the marker format the DMS paginator
// already understands (see smart-dms/internal/services/pages.go).

/** Rewrite pdftotext form feeds into explicit, invisible page markers. */
export function withPageMarkers(text) {
  const pages = String(text ?? '')
    .split('\f')
    .map(page => page.trim())
    .filter(Boolean)
  if (!pages.length) return ''
  return pages
    .map((page, i) => `<!-- dms:page=${i + 1} -->\n${page}`)
    .join('\n\n')
}

/** True when a filename/format refers to a PDF, where pages are meaningful. */
export function isPdf(format, filename = '') {
  if (format === 'pdf') return true
  const ext = (String(filename).split('.').pop() || '').toLowerCase()
  return ext === 'pdf'
}
