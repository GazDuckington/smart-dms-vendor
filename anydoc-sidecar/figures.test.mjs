import assert from 'node:assert/strict'
import test from 'node:test'

import {
  appendFigureBlocks,
  chartSeriesText,
  figureBlock,
  markedPageMap,
  smartArtText,
} from './figures.mjs'

test('figure blocks carry page and source markers', () => {
  const block = figureBlock(3, 'pdf-image', 'Flow: A → B', 'A B')
  assert.match(block, /^<!-- dms:figure page=3 source=pdf-image -->/)
  assert.match(block, /\[Diagram description\] Flow: A → B/)
  assert.match(block, /\[Text visible in diagram\] A B/)
  assert.match(block, /<!-- \/dms:figure -->$/)
})

test('figure blocks are appended to their logical page', () => {
  const markdown = [
    '<!-- dms:page=1 -->',
    'intro text',
    '',
    '<!-- dms:page=2 -->',
    'page two text',
  ].join('\n')
  const b1 = figureBlock(1, 'chart', 'Chart page one')
  const b2 = figureBlock(2, 'pdf-page', 'Chart page two')

  const out = appendFigureBlocks(markdown, [b2, b1])
  assert.ok(out.indexOf(b1) > out.indexOf('<!-- dms:page=1 -->'))
  assert.ok(out.indexOf(b1) < out.indexOf('<!-- dms:page=2 -->'))
  assert.ok(out.indexOf(b2) > out.indexOf('<!-- dms:page=2 -->'))
  assert.equal(markedPageMap(out).get(2).includes('Chart page two'), true)
})

test('chart XML labels and values become searchable text', () => {
  const xml = `
    <c:chart><c:plotArea>
      <c:ser>
        <c:tx><c:v>Revenue</c:v></c:tx>
        <c:cat><c:strRef><c:strCache><c:pt><c:v>Q1</c:v></c:pt><c:pt><c:v>Q2</c:v></c:pt></c:strCache></c:strRef></c:cat>
        <c:val><c:numRef><c:numCache><c:pt><c:v>10</c:v></c:pt><c:pt><c:v>14</c:v></c:pt></c:numCache></c:numRef></c:val>
      </c:ser>
    </c:plotArea></c:chart>`
  const text = chartSeriesText(xml)
  assert.match(text, /^Chart:/)
  assert.match(text, /Revenue/)
  assert.equal(text.includes('<c:v>'), false)
  assert.match(text, /categories: Q1, Q2/)
  assert.match(text, /values: 10, 14/)
})

test('SmartArt runs are joined in document order', () => {
  const text = smartArtText('<a:t>Submit</a:t><a:t>Review</a:t><a:t>Approve</a:t>')
  assert.equal(text, 'SmartArt: Submit → Review → Approve')
})
