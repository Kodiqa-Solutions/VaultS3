import { apiFetch } from './client'

export interface Version {
  versionId: string
  size: number
  lastModified: number
  etag: string
  isLatest: boolean
  deleteMarker: boolean
  contentType: string
}

// The shape GET /versions/diff answers with (internal/versioning/diff.go).
// The dashboard used to expect {isText, lines[].content, metaA, metaB}, a shape
// the server never sent, so every diff showed as a binary comparison with an
// empty table. The server shape is the API, the client adapts to it.
export interface DiffLine {
  type: string  // "add" | "remove" | "equal"
  line: string
  num?: number
}

export interface DiffResponse {
  type: string  // "text" | "binary"
  lines?: DiffLine[]
  meta_diff?: Record<string, [string, string]>
  size_a: number
  size_b: number
}

export interface DiffMetaRow {
  property: string
  a: string
  b: string
}

// What the diff viewer renders.
export interface DiffResult {
  isText: boolean
  lines: { type: string; content: string }[]
  meta: DiffMetaRow[]
}

// toDiffResult turns the server answer into what the viewer renders. The size
// row always comes first, so the metadata table is never empty even when the
// two versions differ only in content; the other rows are the properties the
// server reports as different, in a stable order.
export function toDiffResult(r: DiffResponse): DiffResult {
  const metaDiff = r.meta_diff ?? {}
  const meta: DiffMetaRow[] = [{ property: 'size', a: String(r.size_a ?? ''), b: String(r.size_b ?? '') }]
  for (const property of Object.keys(metaDiff).sort()) {
    if (property === 'size') continue
    const pair = metaDiff[property] ?? ['', '']
    meta.push({ property, a: String(pair[0] ?? ''), b: String(pair[1] ?? '') })
  }
  return {
    isText: r.type === 'text',
    lines: (r.lines ?? []).map((l) => ({ type: l.type, content: l.line ?? '' })),
    meta,
  }
}

export interface VersionTag {
  name: string
  bucket: string
  key: string
  versionId: string
  createdAt?: number
}

export function listVersions(bucket: string, key: string): Promise<Version[]> {
  return apiFetch<Version[]>(`/versions?bucket=${encodeURIComponent(bucket)}&key=${encodeURIComponent(key)}`)
}

export async function getVersionDiff(bucket: string, key: string, v1: string, v2: string): Promise<DiffResult> {
  const r = await apiFetch<DiffResponse>(
    `/versions/diff?bucket=${encodeURIComponent(bucket)}&key=${encodeURIComponent(key)}&v1=${encodeURIComponent(v1)}&v2=${encodeURIComponent(v2)}`
  )
  return toDiffResult(r)
}

export function getVersionTags(bucket: string, key: string): Promise<VersionTag[]> {
  return apiFetch<VersionTag[]>(
    `/versions/tags?bucket=${encodeURIComponent(bucket)}&key=${encodeURIComponent(key)}`
  )
}

export function createVersionTag(bucket: string, key: string, versionId: string, tag: string): Promise<void> {
  return apiFetch<void>('/versions/tags', {
    method: 'POST',
    body: JSON.stringify({ bucket, key, versionId, tag }),
  })
}

export function deleteVersionTag(bucket: string, key: string, tag: string): Promise<void> {
  return apiFetch<void>(
    `/versions/tags?bucket=${encodeURIComponent(bucket)}&key=${encodeURIComponent(key)}&tag=${encodeURIComponent(tag)}`,
    { method: 'DELETE' }
  )
}

// Rollback writes the chosen version again as a new latest version, and answers
// with that new version's id.
export function rollbackVersion(bucket: string, key: string, versionId: string): Promise<{ versionId?: string }> {
  return apiFetch<{ versionId?: string }>('/versions/rollback', {
    method: 'POST',
    body: JSON.stringify({ bucket, key, versionId }),
  })
}
