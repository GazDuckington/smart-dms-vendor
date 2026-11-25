export type AdminSession = { key: string }

const store = {
  key() { return sessionStorage.getItem('gw_admin_key') || localStorage.getItem('gw_admin_key') || '' },
  set(k: string) { sessionStorage.setItem('gw_admin_key', k); localStorage.setItem('gw_admin_key', k) },
  clear() { sessionStorage.removeItem('gw_admin_key'); localStorage.removeItem('gw_admin_key') },
}

export function getAdminKey() { return store.key() }
export function setAdminKey(k: string) { store.set(k) }
export function clearAdminKey() { store.clear() }

export async function adminApi<T>(path: string, init: RequestInit & { bodyObj?: any } = {}): Promise<T> {
  const headers = new Headers(init.headers || {})
  headers.set('X-API-Key', store.key())
  let body = init.body
  if (init.bodyObj !== undefined) {
    headers.set('Content-Type', 'application/json')
    body = JSON.stringify(init.bodyObj)
  }
  const res = await fetch(path, { ...init, headers, body })
  if (res.status === 401) {
    clearAdminKey()
    throw new Error('unauthorized')
  }
  const text = await res.text()
  const data = text ? JSON.parse(text) : null
  if (!res.ok) throw new Error(data?.error || `HTTP ${res.status}`)
  return data as T
}
