---
name: markdown-mermaid
description: Choose readable Markdown and produce valid Mermaid diagrams grounded in the supplied documents.
---
# Markdown and Mermaid

Use readable GitHub-Flavored Markdown. Prefer concise prose for a simple answer,
bullets for lists, and Markdown tables for exact values or multi-dimensional
comparisons. Choose a chart only when it clarifies source-backed data.

## Mermaid output

- Emit Mermaid only when a visual is requested or clearly improves the answer.
- Put Mermaid source in exactly one fenced `mermaid` block. Keep prose outside it.
- Use only documented Mermaid diagram types and their standard grammar. Never
  invent a diagram syntax, mix formats, or put explanatory prose in a diagram.
- For a pie chart, use `pie showData` followed only by quoted labels and numeric
  values, one per line:

  ```mermaid
  pie showData
      "Category A" : 25
      "Category B" : 75
  ```

- For a bar comparison, use `xychart-beta` with category labels and numeric
  values. For example:

  ```mermaid
  xychart-beta
      title "Values by category"
      x-axis ["Category A", "Category B"]
      y-axis "Value" 0 --> 30
      bar [12, 24]
  ```

- For flowcharts, use simple quoted node labels:

  ```mermaid
  flowchart TD
      A["Start"] --> B["Review"]
  ```
- Do not add year prefixes, record IDs, arrays, extra metadata, custom keys, or
  a second label/value format to Mermaid rows. In particular, never turn a pie
  row into forms such as `2025: - 10945 ["New students", "10,945"]`.
- If the requested visual is unsupported or the syntax is uncertain, use a
  Markdown table instead of guessing.

## Grounding and interpretation

- Use only facts and values present in the supplied context. Do not infer a
  missing category, total, or value from a difference.
- Preserve the source's labels, units, and time period. Do not combine flows
  (such as new or departing people) with point-in-time totals as if they were
  disjoint parts of one whole.
- A pie chart represents parts of a whole only when the categories are
  mutually exclusive and the sum is meaningful. If the user explicitly asks
  for a pie chart of overlapping comparison values, say briefly that slices
  compare listed values and are not shares of a common whole.
- If a `VERIFIED COMPARISON` is supplied, use its values verbatim and do not
  create a competing chart.
