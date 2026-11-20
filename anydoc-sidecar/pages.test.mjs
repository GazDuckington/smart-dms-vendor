import assert from 'node:assert/strict'
import { test } from 'node:test'
import { isPdf, withPageMarkers } from './pages.mjs'

test('withPageMarkers rewrites pdftotext form feeds into DMS markers', () => {
  const text = 'first page students 120\n\fsecond page students 512\n\f'
  const marked = withPageMarkers(text)
  assert.match(marked, /^<!-- dms:page=1 -->\nfirst page students 120/)
  assert.match(marked, /<!-- dms:page=2 -->\nsecond page students 512/)
  assert.doesNotMatch(marked, /page=3/)
  assert.doesNotMatch(marked, /\f/)
})

test('withPageMarkers keeps a single unbroken page', () => {
  assert.equal(withPageMarkers('only page'), '<!-- dms:page=1 -->\nonly page')
})

test('isPdf detects PDF by format or filename', () => {
  assert.equal(isPdf('pdf'), true)
  assert.equal(isPdf(null, 'Laporan-Tahunan.pdf'), true)
  assert.equal(isPdf('docx', 'report.docx'), false)
})
