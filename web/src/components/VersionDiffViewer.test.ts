import { describe, it, expect, beforeEach, vi } from 'vitest'
import React from 'react'
import { renderToString } from 'react-dom/server'
import { getVersionDiff } from '../api/versions'
import { DiffContent } from './VersionDiffViewer'

function createStorage(): Storage {
  const m = new Map<string, string>()
  return {
    get length() { return m.size },
    clear: () => m.clear(),
    getItem: (k: string) => (m.has(k) ? m.get(k)! : null),
    key: (i: number) => Array.from(m.keys())[i] ?? null,
    removeItem: (k: string) => { m.delete(k) },
    setItem: (k: string, v: string) => { m.set(k, String(v)) },
  }
}

function serve(body: unknown) {
  globalThis.fetch = vi.fn(async () => new Response(JSON.stringify(body), { status: 200 })) as unknown as typeof fetch
}

beforeEach(() => {
  globalThis.localStorage = createStorage()
  globalThis.sessionStorage = createStorage()
  localStorage.setItem('vaults3_token', 'jwt-abc')
})

// These bodies are exactly what internal/versioning/diff.go encodes. The
// dashboard used to read isText, lines[].content, metaA and metaB, none of
// which the server sends, so a text file showed as a binary comparison with
// an empty table.
describe('version diff', () => {
  it('shows a text diff with its lines and the metadata that differs', async () => {
    serve({
      type: 'text',
      lines: [
        { type: 'equal', line: 'hello', num: 1 },
        { type: 'remove', line: 'old line' },
        { type: 'add', line: 'new line', num: 2 },
      ],
      meta_diff: { size: ['15', '15'], etag: ['"aaa"', '"bbb"'] },
      size_a: 15,
      size_b: 15,
    })
    const diff = await getVersionDiff('b', 'notes.txt', 'v1', 'v2')
    expect(diff.isText).toBe(true)
    expect(diff.lines.map((l) => `${l.type}:${l.content}`)).toEqual(['equal:hello', 'remove:old line', 'add:new line'])

    const html = renderToString(React.createElement(DiffContent, { diff }))
    expect(html).not.toContain('Binary Comparison')
    expect(html).toContain('3<!-- --> lines')
    expect(html).toContain('old line')
    expect(html).toContain('new line')
    expect(html).toContain('etag')
    expect(html).toContain('&quot;bbb&quot;')
  })

  it('fills the metadata table for a binary object', async () => {
    serve({
      type: 'binary',
      meta_diff: { size: ['10', '20'], content_type: ['image/png', 'image/jpeg'], 'tag:team': ['a', ''] },
      size_a: 10,
      size_b: 20,
    })
    const diff = await getVersionDiff('b', 'pic', 'v1', 'v2')
    expect(diff.isText).toBe(false)
    expect(diff.meta).toEqual([
      { property: 'size', a: '10', b: '20' },
      { property: 'content_type', a: 'image/png', b: 'image/jpeg' },
      { property: 'tag:team', a: 'a', b: '' },
    ])
    const html = renderToString(React.createElement(DiffContent, { diff }))
    expect(html).toContain('Binary Comparison')
    expect(html).toContain('image/jpeg')
  })

  // The server leaves meta_diff and lines out when they are empty (omitempty),
  // for example two identical empty text versions.
  it('copes with an answer that has no lines and no meta_diff', async () => {
    serve({ type: 'text', size_a: 0, size_b: 0 })
    const diff = await getVersionDiff('b', 'empty.txt', 'v1', 'v2')
    expect(diff.isText).toBe(true)
    expect(diff.lines).toEqual([])
    expect(diff.meta).toEqual([{ property: 'size', a: '0', b: '0' }])
    expect(() => renderToString(React.createElement(DiffContent, { diff }))).not.toThrow()
  })
})
