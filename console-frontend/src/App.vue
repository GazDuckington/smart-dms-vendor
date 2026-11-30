<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { adminApi, clearAdminKey, getAdminKey, setAdminKey } from '@/composables/api'
import type { BillingEvent, Invoice, Subscription, Tenant } from '@/types'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Badge } from '@/components/ui/badge'
import { Textarea } from '@/components/ui/textarea'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'

const authed = ref(!!getAdminKey())
const loginKey = ref('')
const loginErr = ref('')
const tab = ref<'tenants' | 'subscriptions' | 'invoices' | 'cors'>('tenants')
const busy = ref(false)
const msg = ref('')
const err = ref('')

const tenants = ref<Tenant[]>([])
const subs = ref<Subscription[]>([])
const invoices = ref<Invoice[]>([])
const events = ref<BillingEvent[]>([])
const usageRows = ref<any[]>([])
const activeOrigins = ref<string[]>([])

const newTenant = ref({ name: '', balanceRp: 0, subscriptionId: '' })
const newSub = ref({ name: '', billing_mode: 'prepaid', monthly_price_rp: 0, included_token_credits: 0, token_pack_price_rp: 0, token_pack_credits: 0, overage_price_rp_per_credit: 1, overage_credit_limit: 0 })
const newInv = ref({ tenant_id: '', ref: '', currency: 'IDR', amountRp: 0, period_start: '', period_end: '', due_date: '', note: '', linesText: '' })

const keyBanner = ref<{ name: string; key: string } | null>(null)
const editTenant = ref<Tenant | null>(null)
const editSub = ref<Subscription | null>(null)
const detailTenant = ref<Tenant | null>(null)
const detailTab = ref<'usage' | 'webhooks' | 'alerts'>('usage')
const detailUsage = ref<any[]>([])
const webhooks = ref<any[]>([])
const alerts = ref<any[]>([])
const newWebhookUrl = ref('')

const fmtRp = (micro?: number) => 'Rp ' + ((micro || 0) / 1_000_000).toLocaleString('id-ID', { maximumFractionDigits: 0 })
const fmtCredits = (micro?: number) => ((micro || 0) / 1_000_000).toLocaleString('id-ID', { maximumFractionDigits: 2 }) + ' credits'
const fmtN = (n?: number) => {
  const v = n || 0
  if (v >= 1_000_000) return (v / 1_000_000).toFixed(1) + 'M'
  if (v >= 1_000) return (v / 1_000).toFixed(1) + 'k'
  return String(v)
}
const modeLabel = (m?: string) => m === 'postpaid_overage' ? 'Postpaid (monthly bill)' : 'Prepaid (token packages)'
// Proof URLs are stored as pasted strings; only allow http(s) links so a tenant
// cannot turn the console cell into a javascript: link. Other values are shown
// as plain text for copy/paste.
const proofHref = (value?: string) => {
  try { return ['http:', 'https:'].includes(new URL(String(value || '')).protocol) ? String(value) : '' }
  catch { return '' }
}

async function refreshAll() {
  busy.value = true; err.value = ''
  try {
    const [td, sd] = await Promise.all([
      adminApi<{ data: Tenant[] }>('/api/admin/tenants'),
      adminApi<{ data: Subscription[] }>('/api/admin/subscriptions'),
    ])
    tenants.value = td.data || []
    subs.value = sd.data || []
    activeOrigins.value = Array.from(new Set(tenants.value.filter(t => t.enabled).flatMap(t => t.allowed_origins || []))).filter(Boolean)
    if (tab.value === 'invoices') await loadInvoices()
  } catch (e: any) { err.value = e.message || String(e); if (e.message === 'unauthorized') authed.value = false }
  finally { busy.value = false }
}

async function login() {
  loginErr.value = ''
  setAdminKey(loginKey.value.trim())
  try { await adminApi('/api/admin/tenants'); authed.value = true; await refreshAll() }
  catch (e: any) { clearAdminKey(); authed.value = false; loginErr.value = e.message || 'Invalid admin key' }
}
function logout() { clearAdminKey(); authed.value = false; loginKey.value = '' }

async function createTenant() {
  if (!newTenant.value.name.trim()) return
  try {
    const body: any = { name: newTenant.value.name.trim(), balance_micro: Math.round((newTenant.value.balanceRp || 0) * 1_000_000 / 16000) } // legacy compat; prefer token purchase
    if (newTenant.value.subscriptionId) body.subscription_id = Number(newTenant.value.subscriptionId)
    const r = await adminApi<any>('/api/admin/tenants', { method: 'POST', bodyObj: body })
    keyBanner.value = { name: r.name || body.name, key: r.key }
    newTenant.value = { name: '', balanceRp: 0, subscriptionId: '' }
    msg.value = 'Tenant created'
    await refreshAll()
  } catch (e: any) { err.value = e.message }
}

async function saveTenantEdit() {
  if (!editTenant.value) return
  const t = editTenant.value
  const body: any = { name: t.name, enabled: t.enabled, allowed_origins: (t.allowed_origins || []) }
  if ((t as any)._clearSub) body.clear_subscription = true
  else if (t.subscription?.id) body.subscription_id = t.subscription.id
  await adminApi(`/api/admin/tenants/${t.id}`, { method: 'PUT', bodyObj: body })
  editTenant.value = null; await refreshAll()
}

async function regenKey(t: Tenant) {
  if (!confirm(`Regenerate API key for ${t.name}? The current key stops working immediately.`)) return
  const r = await adminApi<any>(`/api/admin/tenants/${t.id}/regenerate-key`, { method: 'POST' })
  keyBanner.value = { name: r.name || t.name, key: r.key }; await refreshAll()
}
async function showKey(t: Tenant) {
  const r = await adminApi<any>(`/api/admin/tenants/${t.id}/key`)
  keyBanner.value = { name: r.name || t.name, key: r.key }
}
async function tokenPurchase(t: Tenant) {
  const credits = prompt(`Credit AI credits for ${t.name} (whole credits):`, '100000')
  if (credits == null) return
  const n = Number(credits)
  if (!(n > 0)) { alert('AI credits must be positive'); return }
  const key = crypto.randomUUID ? crypto.randomUUID() : `console-${Date.now()}`
  await adminApi(`/api/admin/tenants/${t.id}/token-purchases`, { method: 'POST', bodyObj: { token_credits: Math.round(n), idempotency_key: key } })
  await refreshAll()
}
async function assignSub(t: Tenant, subId: string) {
  const body: any = subId === '' ? { clear_subscription: true } : { subscription_id: Number(subId) }
  await adminApi(`/api/admin/tenants/${t.id}`, { method: 'PUT', bodyObj: body }); await refreshAll()
}

async function createSub() {
  if (!newSub.value.name.trim()) return
  err.value=''; msg.value=''
  const s = newSub.value
  const body: any = {
    name: s.name.trim(), billing_mode: s.billing_mode, currency: 'IDR',
    monthly_price_micro: Math.round((Number(s.monthly_price_rp)||0) * 1_000_000),
    included_token_credits: Number(s.included_token_credits)||0,
    token_pack_price_micro: Math.round((Number(s.token_pack_price_rp)||0) * 1_000_000),
    token_pack_credits: Number(s.token_pack_credits)||0,
    overage_price_micro_per_credit: Math.round((Number(s.overage_price_rp_per_credit)||0) * 1_000_000),
    overage_credit_limit_token_micro: Math.round((Number(s.overage_credit_limit)||0) * 1_000_000),
  }
  try {
    await adminApi('/api/admin/subscriptions', { method: 'POST', bodyObj: body })
    newSub.value = { name: '', billing_mode: 'prepaid', monthly_price_rp: 0, included_token_credits: 0, token_pack_price_rp: 0, token_pack_credits: 0, overage_price_rp_per_credit: 1, overage_credit_limit: 0 }
    msg.value='Subscription product created'
    await refreshAll()
  } catch(e:any){ err.value=e.message||String(e) }
}
async function saveSubEdit() {
  if (!editSub.value) return
  err.value = ''; msg.value = ''
  const s: any = editSub.value
  const body: any = {
    name: s.name, billing_mode: s.billing_mode, currency: 'IDR',
    monthly_price_micro: Math.round((Number(s.monthly_price_rp)||0) * 1_000_000),
    included_token_credits: Number(s.included_token_credits)||0,
    token_pack_price_micro: Math.round((Number(s.token_pack_price_rp)||0) * 1_000_000),
    token_pack_credits: Number(s.token_pack_credits)||0,
    overage_price_micro_per_credit: Math.round((Number(s.overage_price_rp_per_credit)||0) * 1_000_000),
    overage_credit_limit_token_micro: Math.round((Number(s.overage_credit_limit)||0) * 1_000_000),
  }
  try {
    await adminApi(`/api/admin/subscriptions/${s.id}`, { method: 'PUT', bodyObj: body })
    editSub.value = null
    msg.value = 'Subscription product updated'
    await refreshAll()
  } catch (e: any) { err.value = e.message || String(e) }
}
async function delSub(s: Subscription) { if (!confirm(`Delete subscription "${s.name}"?`)) return; await adminApi(`/api/admin/subscriptions/${s.id}`, { method: 'DELETE' }); await refreshAll() }

function parseInvoiceLines(text: string) {
  return String(text || '').split('\n').map(s => s.trim()).filter(Boolean).map((line, i) => {
    const [description, qty, unitRp] = line.split('|').map(s => s.trim())
    const quantity = Number(qty), unit_amount_micro = Math.round(Number(unitRp) * 1_000_000)
    if (!description || !(quantity > 0) || !(unit_amount_micro > 0)) throw new Error(`Line ${i+1} must be description|quantity|unitRp`)
    return { description, quantity, unit_amount_micro }
  })
}
async function loadInvoices() {
  const [id, ed] = await Promise.all([
    adminApi<{ data: Invoice[] }>('/api/admin/invoices'),
    adminApi<{ data: BillingEvent[] }>('/api/admin/billing-events'),
  ])
  invoices.value = id.data || []; events.value = ed.data || []
  const perTenant = await Promise.all(tenants.value.map(async t => {
    try { const d = await adminApi<{ data: any[] }>(`/api/admin/tenants/${t.id}/usage-by-model`); return (d.data||[]).map(r => ({ tenant: t.name, ...r })) }
    catch { return [] }
  }))
  usageRows.value = perTenant.flat()
}
async function createInvoice() {
  try {
    const lines = parseInvoiceLines(newInv.value.linesText)
    const body: any = {
      tenant_id: Number(newInv.value.tenant_id), currency: newInv.value.currency,
      ref: newInv.value.ref.trim() || undefined,
      period_start: newInv.value.period_start || undefined, period_end: newInv.value.period_end || undefined,
      due_date: newInv.value.due_date || undefined, note: newInv.value.note || undefined,
      amount_micro: Math.round((Number(newInv.value.amountRp)||0) * 1_000_000), lines,
    }
    if (newInv.value.currency === 'IDR') body.exchange_rate = 16000
    await adminApi('/api/admin/invoices', { method: 'POST', bodyObj: body })
    newInv.value = { tenant_id: newInv.value.tenant_id, ref: '', currency: 'IDR', amountRp: 0, period_start: '', period_end: '', due_date: '', note: '', linesText: '' }
    await loadInvoices(); msg.value = 'Invoice created'
  } catch (e: any) { err.value = e.message }
}
async function invoiceAction(act: 'send'|'void'|'paid', ref: string) {
  if (act === 'void' && !confirm(`Void invoice ${ref}?`)) return
  if (act === 'paid' && !confirm(`Mark ${ref} paid? This credits/settles once.`)) return
  const path = act === 'send' ? `/send` : act === 'void' ? `/void` : `/mark-paid`
  await adminApi(`/api/admin/invoices/${encodeURIComponent(ref)}${path}`, { method: 'POST', bodyObj: {} })
  await loadInvoices(); await refreshAll()
}
async function printInvoice(ref: string) {
  const inv = await adminApi<Invoice>(`/api/admin/invoices/${encodeURIComponent(ref)}`)
  const win = window.open('', '_blank'); if (!win) return alert('Popup blocked')
  const lines = (inv.lines?.length ? inv.lines : [{ description: 'Charge', quantity: 1, unit_amount_micro: inv.amount_micro, amount_micro: inv.amount_micro }])
    .map(l => `<tr><td>${l.description}</td><td style="text-align:right">${l.quantity}</td><td style="text-align:right">${fmtRp(l.unit_amount_micro)}</td><td style="text-align:right">${fmtRp(l.amount_micro||l.unit_amount_micro*l.quantity)}</td></tr>`).join('')
  win.document.write(`<!doctype html><html><head><meta charset="utf-8"><title>${inv.ref}</title><style>body{font:14px system-ui;margin:40px;color:#111}table{width:100%;border-collapse:collapse}th,td{padding:8px;border-bottom:1px solid #ddd;text-align:left}th{font-size:12px;color:#555;text-transform:uppercase}</style></head><body><button onclick="print()">Print</button><h1>Invoice ${inv.ref}</h1><p>Status: ${inv.status} · ${inv.tenant_name || inv.tenant_id}</p><p>Period: ${inv.period_start||'—'} to ${inv.period_end||'—'} · Due: ${inv.due_date||'—'}</p><table><thead><tr><th>Description</th><th>Qty</th><th>Unit</th><th>Amount</th></tr></thead><tbody>${lines}</tbody><tfoot><tr><td colspan="3"><strong>Total</strong></td><td style="text-align:right"><strong>${fmtRp(inv.amount_micro)}</strong></td></tr></tfoot></table>${inv.note?`<p><strong>Note</strong><br>${inv.note}</p>`:''}</body></html>`)
  win.document.close()
}
async function generateOverage() {
  await adminApi('/api/admin/invoices/generate-overage', { method: 'POST', bodyObj: {} })
  await loadInvoices(); msg.value = 'Overage invoices generated/loaded'
}
async function approveEvent(id: number) {
  if (!confirm(`Approve billing event ${id}? Credits/settles once.`)) return
  await adminApi(`/api/admin/billing-events/${id}/approve`, { method: 'POST' }); await loadInvoices(); await refreshAll()
}

async function openTenant(t: Tenant) {
  detailTenant.value = t; detailTab.value = 'usage'; await loadTenantDetails()
}
async function loadTenantDetails() {
  if (!detailTenant.value) return
  const id = detailTenant.value.id
  const [u, w, a] = await Promise.all([
    adminApi<{ data: any[] }>(`/api/admin/tenants/${id}/usage-by-model`).catch(() => ({ data: [] })),
    adminApi<{ data: any[] }>(`/api/admin/tenants/${id}/webhooks`).catch(() => ({ data: [] })),
    adminApi<{ data: any[] }>(`/api/admin/tenants/${id}/alerts`).catch(() => ({ data: [] })),
  ])
  detailUsage.value = u.data || []; webhooks.value = w.data || []; alerts.value = a.data || []
}
async function addWebhook() {
  if (!detailTenant.value || !newWebhookUrl.value.trim()) return
  const r = await adminApi<any>(`/api/admin/tenants/${detailTenant.value.id}/webhooks`, { method: 'POST', bodyObj: { url: newWebhookUrl.value.trim() } })
  if (r?.secret) alert(`Webhook secret (save now):\n\n${r.secret}`)
  newWebhookUrl.value = ''; await loadTenantDetails()
}
async function delWebhook(id: number) { if (!confirm('Delete webhook?')) return; await adminApi(`/api/admin/webhooks/${id}`, { method: 'DELETE' }); await loadTenantDetails() }

function copyKey() { if (keyBanner.value?.key) navigator.clipboard?.writeText(keyBanner.value.key); msg.value = 'Copied key' }
onMounted(() => { if (authed.value) refreshAll() })
</script>

<template>
  <div v-if="!authed" class="min-h-screen flex items-center justify-center p-6 bg-slate-100">
    <Card class="w-full max-w-md">
      <CardHeader>
        <CardTitle>AI Gateway Console</CardTitle>
        <CardDescription>Enter the vendor admin key (<code>GATEWAY_ADMIN_KEY</code>) to manage tenants, subscription products, invoices, and billing events.</CardDescription>
      </CardHeader>
      <CardContent class="space-y-4">
        <div class="space-y-2"><Label>Admin key</Label><Input v-model="loginKey" type="password" placeholder="GATEWAY_ADMIN_KEY" @keyup.enter="login" /></div>
        <p v-if="loginErr" class="text-sm text-red-600">{{ loginErr }}</p>
        <Button class="w-full" @click="login">Unlock</Button>
      </CardContent>
    </Card>
  </div>

  <div v-else class="min-h-screen">
    <header class="sticky top-0 z-10 border-b bg-white/95 backdrop-blur px-6 py-4 flex items-center justify-between">
      <div>
        <h1 class="text-lg font-semibold text-slate-900">AI Gateway · Superadmin Console</h1>
        <p class="text-sm text-slate-500">Manage tenants, IDR subscription products, token packages, invoices, and payment approvals.</p>
      </div>
      <div class="flex gap-2">
        <a href="/billing-docs.html" target="_blank" class="inline-flex items-center rounded-md border px-3 py-2 text-sm hover:bg-slate-50">Billing docs</a>
        <Button variant="outline" @click="logout">Lock</Button>
      </div>
    </header>

    <main class="max-w-7xl mx-auto p-6 space-y-4">
      <div v-if="msg" class="rounded-md border border-emerald-200 bg-emerald-50 px-4 py-2 text-sm text-emerald-800">{{ msg }}</div>
      <div v-if="err" class="rounded-md border border-red-200 bg-red-50 px-4 py-2 text-sm text-red-700">{{ err }}</div>
      <div v-if="keyBanner" class="rounded-md border border-amber-300 bg-amber-50 p-4">
        <div class="flex items-start justify-between gap-4">
          <div><div class="font-medium text-amber-900">API key — {{ keyBanner.name }}</div><div class="text-xs text-amber-800">Shown once. Copy it now; the tenant app uses this key.</div><code class="mt-2 block break-all rounded bg-white px-2 py-1 text-xs">{{ keyBanner.key }}</code></div>
          <div class="flex gap-2"><Button size="sm" variant="outline" @click="copyKey">Copy</Button><Button size="sm" variant="ghost" @click="keyBanner=null">Dismiss</Button></div>
        </div>
      </div>

      <div class="flex gap-2">
        <Button :variant="tab==='tenants'?'default':'outline'" @click="tab='tenants'">Tenants</Button>
        <Button :variant="tab==='subscriptions'?'default':'outline'" @click="tab='subscriptions'">Subscription products</Button>
        <Button :variant="tab==='invoices'?'default':'outline'" @click="tab='invoices'; loadInvoices()">Invoices & billing</Button>
        <Button :variant="tab==='cors'?'default':'outline'" @click="tab='cors'">CORS / origins</Button>
        <Button variant="ghost" @click="refreshAll" :disabled="busy">{{ busy ? 'Refreshing…' : 'Refresh' }}</Button>
      </div>

      <Card v-if="tab==='tenants'">
        <CardHeader><CardTitle>Tenants</CardTitle><CardDescription>Create tenants, assign subscription products, manage API keys, and credit AI credits.</CardDescription></CardHeader>
        <CardContent class="space-y-4">
          <div class="grid gap-3 md:grid-cols-4 items-end">
            <div class="space-y-1"><Label>Tenant name</Label><Input v-model="newTenant.name" placeholder="Acme" /></div>
            <div class="space-y-1"><Label>Initial balance (Rp, legacy compat)</Label><Input v-model.number="newTenant.balanceRp" type="number" min="0" /></div>
            <div class="space-y-1"><Label>Subscription product</Label><select v-model="newTenant.subscriptionId" class="h-10 w-full rounded-md border border-input bg-background px-3 text-sm"><option value="">(none)</option><option v-for="s in subs" :key="s.id" :value="String(s.id)">{{ s.name }}</option></select></div>
            <Button @click="createTenant">Create tenant</Button>
          </div>
          <div class="overflow-x-auto rounded-lg border">
            <table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2 text-left">Tenant</th><th class="px-3 py-2 text-left">Subscription</th><th class="px-3 py-2 text-left">Usage (month)</th><th class="px-3 py-2 text-left">Balance / unbilled</th><th class="px-3 py-2 text-right">Actions</th></tr></thead>
              <tbody class="divide-y bg-white">
                <tr v-for="t in tenants" :key="t.id">
                  <td class="px-3 py-2"><div class="font-medium">{{ t.name }}</div><div class="flex gap-1 mt-1"><Badge :variant="t.enabled?'secondary':'destructive'">{{ t.enabled?'enabled':'disabled' }}</Badge><Badge variant="outline">{{ modeLabel(t.billing_mode) }}</Badge></div></td>
                  <td class="px-3 py-2"><select class="h-9 rounded-md border px-2 text-sm" :value="t.subscription?.id||''" @change="assignSub(t, ($event.target as HTMLSelectElement).value)"><option value="">(none)</option><option v-for="s in subs" :key="s.id" :value="s.id">{{ s.name }}</option></select></td>
                  <td class="px-3 py-2 text-xs text-slate-600">In {{ fmtN(t.usage_this_month?.input_tokens) }} / Out {{ fmtN(t.usage_this_month?.output_tokens) }}<div>{{ fmtRp(t.usage_this_month?.cost_micro) }} used</div></td>
                  <td class="px-3 py-2"><div class="font-medium">{{ fmtCredits(t.balance_token_micro) }}</div><div class="text-xs text-slate-500" v-if="(t.unbilled_postpaid_token_micro||0)>0">Unbilled {{ fmtCredits(t.unbilled_postpaid_token_micro) }}</div></td>
                  <td class="px-3 py-2"><div class="flex justify-end gap-2 flex-wrap"><Button size="sm" variant="outline" @click="showKey(t)">Show key</Button><Button size="sm" variant="outline" @click="tokenPurchase(t)">Credit AI credits</Button><Button size="sm" variant="outline" @click="regenKey(t)">Regenerate key</Button><Button size="sm" variant="outline" @click="editTenant={...t, allowed_origins:[...(t.allowed_origins||[])]}">Edit</Button><Button size="sm" variant="ghost" @click="openTenant(t)">Details</Button></div></td>
                </tr>
                <tr v-if="tenants.length===0"><td colspan="5" class="px-3 py-8 text-center text-slate-500">No tenants yet.</td></tr>
              </tbody>
            </table>
          </div>
        </CardContent>
      </Card>

      <Card v-if="tab==='subscriptions'">
        <CardHeader><CardTitle>Subscription products</CardTitle><CardDescription>Define prepaid AI-credit products and postpaid monthly-billed plans. Amounts are IDR-first.</CardDescription></CardHeader>
        <CardContent class="space-y-4">
          <div class="rounded-lg border border-sky-200 bg-sky-50 p-4 text-sm text-sky-950 space-y-2">
            <div class="font-medium">AI Credits pricing guide</div>
            <ul class="list-disc pl-5 space-y-1 text-xs">
              <li><b>AI credits</b> are the only customer-facing usage unit. 1 AI credit = Rp 1 (stored as 1,000,000 micro-units). AI usage debits AI credits from actual model cost.</li>
              <li><b>Prepaid wallet</b>: tenant buys AI credits; payment proof is approved by vendor; credits are added to balance. AI is blocked when balance reaches 0.</li>
              <li><b>Postpaid monthly</b>: tenant uses AI now; unbilled usage accumulates and is invoiced at month end. AI is blocked only when unbilled usage reaches credit limit.</li>
              <li><b>Monthly price (Rp)</b>: optional recurring platform fee.</li>
              <li><b>Included AI credits</b>: optional monthly bundle included in plan (reporting/product info).</li>
              <li><b>Credit pack price/credits</b>: prepaid pack, e.g. 100,000 AI credits for Rp 100.000. Tenant enters credits to buy; total IDR is calculated.</li>
              <li><b>Overage price (Rp/credit)</b>: price per AI credit beyond included/prepaid coverage; used for postpaid billing.</li>
              <li><b>Credit limit (credits)</b>: required for postpaid; max unbilled exposure before blocking.</li>
              <li><b>Legacy model token allotments</b> are not enforced in the AI-credits model.</li>
            </ul>
          </div>
          <div class="grid gap-3 md:grid-cols-4 items-end">
            <div class="space-y-1"><Label>Name</Label><Input v-model="newSub.name" placeholder="Starter Prepaid" /></div>
            <div class="space-y-1"><Label>Billing mode</Label><select v-model="newSub.billing_mode" class="h-10 w-full rounded-md border border-input bg-background px-3 text-sm"><option value="prepaid">Prepaid (token packages)</option><option value="postpaid_overage">Postpaid (monthly billed)</option></select></div>
            <div class="space-y-1"><Label>Monthly price (Rp)</Label><Input v-model.number="newSub.monthly_price_rp" type="number" min="0" /><p class="text-[11px] text-slate-500">Fixed recurring fee in IDR.</p></div>
            <div class="space-y-1"><Label>Included AI credits</Label><Input v-model.number="newSub.included_token_credits" type="number" min="0" /><p class="text-[11px] text-slate-500">AI credits included per month. 0 means no included monthly bundle.</p></div>
            <div class="space-y-1"><Label>AI credit pack price (Rp)</Label><Input v-model.number="newSub.token_pack_price_rp" type="number" min="0" /><p class="text-[11px] text-slate-500">Prepaid AI credit pack price in IDR.</p></div>
            <div class="space-y-1"><Label>AI credit pack credits</Label><Input v-model.number="newSub.token_pack_credits" type="number" min="0" /><p class="text-[11px] text-slate-500">AI credits in one prepaid pack.</p></div>
            <div class="space-y-1"><Label>Overage price (Rp/credit)</Label><Input v-model.number="newSub.overage_price_rp_per_credit" type="number" min="0" /><p class="text-[11px] text-slate-500">Price per AI credit for overage/postpaid billing.</p></div>
            <div class="space-y-1"><Label>Credit limit (AI credits)</Label><Input v-model.number="newSub.overage_credit_limit" type="number" min="0" /><p class="text-[11px] text-slate-500">Required for postpaid: max unbilled AI credits before blocking.</p></div>
            <div class="md:col-span-4"><Button @click="createSub">Create product</Button></div>
          </div>
          <div class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2 text-left">Product</th><th class="px-3 py-2">Mode</th><th class="px-3 py-2">Monthly</th><th class="px-3 py-2">Included</th><th class="px-3 py-2">Token pack</th><th class="px-3 py-2">Overage</th><th class="px-3 py-2 text-right">Actions</th></tr></thead>
            <tbody class="divide-y bg-white">
              <tr v-for="s in subs" :key="s.id">
                <td class="px-3 py-2 font-medium">{{ s.name }}</td>
                <td class="px-3 py-2">{{ modeLabel(s.billing_mode) }}</td>
                <td class="px-3 py-2">{{ fmtRp(s.monthly_price_micro) }}</td>
                <td class="px-3 py-2">{{ (s.included_token_credits||0).toLocaleString('id-ID') }} credits</td>
                <td class="px-3 py-2">{{ s.token_pack_credits ? `${Number(s.token_pack_credits).toLocaleString('id-ID')} / ${fmtRp(s.token_pack_price_micro)}` : '—' }}</td>
                <td class="px-3 py-2">{{ s.billing_mode==='postpaid_overage' ? `${fmtRp(s.overage_price_micro_per_credit)}/credit` : '—' }}</td>
                <td class="px-3 py-2 text-right"><Button size="sm" variant="outline" @click="editSub={...s, monthly_price_rp:(s.monthly_price_micro||0)/1_000_000, token_pack_price_rp:(s.token_pack_price_micro||0)/1_000_000, overage_price_rp_per_credit:(s.overage_price_micro_per_credit||0)/1_000_000, overage_credit_limit:(s.overage_credit_limit_token_micro||0)/1_000_000} as any">Edit</Button> <Button size="sm" variant="destructive" @click="delSub(s)">Delete</Button></td>
              </tr>
              <tr v-if="subs.length===0"><td colspan="7" class="px-3 py-8 text-center text-slate-500">No subscription products.</td></tr>
            </tbody></table></div>
        </CardContent>
      </Card>

      <Card v-if="tab==='invoices'">
        <CardHeader><CardTitle>Invoices & billing</CardTitle><CardDescription>Create IDR invoices, generate postpaid overage invoices, and review/approve tenant payment proofs. Approval is the only action that credits balance.</CardDescription></CardHeader>
        <CardContent class="space-y-6">
          <div class="grid gap-3 md:grid-cols-4 items-end">
            <div class="space-y-1"><Label>Tenant</Label><select v-model="newInv.tenant_id" class="h-10 w-full rounded-md border border-input bg-background px-3 text-sm"><option value="">Select tenant</option><option v-for="t in tenants" :key="t.id" :value="String(t.id)">{{ t.name }}</option></select></div>
            <div class="space-y-1"><Label>Invoice ref</Label><Input v-model="newInv.ref" placeholder="auto-generated if blank (e.g. INV-2026-001)" /></div>
            <div class="space-y-1"><Label>Amount (Rp)</Label><Input v-model.number="newInv.amountRp" type="number" min="0" /></div>
            <div class="space-y-1"><Label>Due date</Label><Input v-model="newInv.due_date" type="date" /></div>
            <div class="space-y-1"><Label>Period start</Label><Input v-model="newInv.period_start" type="date" /></div>
            <div class="space-y-1"><Label>Period end</Label><Input v-model="newInv.period_end" type="date" /></div>
            <div class="md:col-span-2 space-y-1"><Label>Lines (description|qty|unitRp per line)</Label><Textarea v-model="newInv.linesText" rows="3" placeholder="AI credit package|1|500000" /></div>
            <div class="md:col-span-4 flex gap-2"><Button @click="createInvoice">Create invoice</Button><Button variant="outline" @click="generateOverage">Generate overage invoices</Button></div>
          </div>

          <div>
            <h3 class="font-medium mb-2">Manual / overage invoices</h3>
            <div class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2 text-left">Ref</th><th class="px-3 py-2">Tenant</th><th class="px-3 py-2">Kind</th><th class="px-3 py-2">Amount</th><th class="px-3 py-2">Credits</th><th class="px-3 py-2">Status</th><th class="px-3 py-2 text-right">Actions</th></tr></thead>
              <tbody class="divide-y bg-white">
                <tr v-for="inv in invoices" :key="inv.ref">
                  <td class="px-3 py-2"><code>{{ inv.ref }}</code></td><td class="px-3 py-2">{{ inv.tenant_name || inv.tenant_id }}</td><td class="px-3 py-2">{{ inv.kind || 'manual' }}</td>
                  <td class="px-3 py-2">{{ fmtRp(inv.amount_micro) }}</td><td class="px-3 py-2">{{ fmtCredits(inv.token_credits_micro) }}</td>
                  <td class="px-3 py-2"><Badge :variant="inv.status==='paid'?'secondary':inv.status==='void'?'destructive':'outline'">{{ inv.status }}</Badge></td>
                  <td class="px-3 py-2 text-right space-x-2"><Button size="sm" variant="ghost" @click="printInvoice(inv.ref)">Print</Button><Button v-if="inv.status==='draft'" size="sm" variant="outline" @click="invoiceAction('send', inv.ref)">Send</Button><Button v-if="inv.status==='draft'||inv.status==='sent'" size="sm" @click="invoiceAction('paid', inv.ref)">{{ inv.kind==='overage'?'Mark settled':'Mark paid' }}</Button><Button v-if="inv.status==='draft'||inv.status==='sent'" size="sm" variant="destructive" @click="invoiceAction('void', inv.ref)">Void</Button></td>
                </tr>
                <tr v-if="invoices.length===0"><td colspan="7" class="px-3 py-8 text-center text-slate-500">No invoices.</td></tr>
              </tbody></table></div>
          </div>

          <div>
            <h3 class="font-medium mb-2">Payment proofs / billing events</h3>
            <div class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2">Tenant</th><th class="px-3 py-2">External ref</th><th class="px-3 py-2">Invoice</th><th class="px-3 py-2">Amount</th><th class="px-3 py-2">Credits</th><th class="px-3 py-2">Status</th><th class="px-3 py-2">Proof</th><th class="px-3 py-2 text-right">Action</th></tr></thead>
              <tbody class="divide-y bg-white">
                <tr v-for="ev in events" :key="ev.id"><td class="px-3 py-2">{{ tenants.find(t=>t.id===ev.tenant_id)?.name || ev.tenant_id }}</td><td class="px-3 py-2"><code>{{ ev.external_ref }}</code></td><td class="px-3 py-2">{{ ev.invoice_ref || '—' }}</td><td class="px-3 py-2">{{ fmtRp(ev.amount_micro) }}</td><td class="px-3 py-2">{{ fmtCredits(ev.token_credits_micro) }}</td><td class="px-3 py-2"><Badge :variant="ev.status==='credited'?'secondary':'outline'">{{ ev.status }}</Badge></td><td class="px-3 py-2"><div class="max-w-[16rem] space-y-0.5"><a v-if="proofHref(ev.proof_url)" :href="proofHref(ev.proof_url)" target="_blank" rel="noopener noreferrer" class="text-blue-600 underline">View proof</a><code v-else-if="ev.proof_url" class="block break-all text-[11px] text-slate-500">{{ ev.proof_url }}</code><span v-else class="text-slate-400">—</span><div v-if="ev.transaction_id" class="max-w-[16rem] truncate text-[11px] text-slate-500" :title="ev.transaction_id">Tx: {{ ev.transaction_id }}</div><div v-if="ev.note" class="max-w-[16rem] truncate text-[11px] text-slate-500" :title="ev.note">Note: {{ ev.note }}</div></div></td><td class="px-3 py-2 text-right"><Button v-if="ev.status==='pending'" size="sm" @click="approveEvent(ev.id)">Approve</Button><span v-else class="text-slate-400">—</span></td></tr>
                <tr v-if="events.length===0"><td colspan="8" class="px-3 py-8 text-center text-slate-500">No billing events.</td></tr>
              </tbody></table></div>
          </div>

          <div>
            <h3 class="font-medium mb-2">Usage by model (this month)</h3>
            <div class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2">Tenant</th><th class="px-3 py-2">Model</th><th class="px-3 py-2">In</th><th class="px-3 py-2">Out</th><th class="px-3 py-2">Cost</th><th class="px-3 py-2">Unpaid</th></tr></thead>
              <tbody class="divide-y bg-white"><tr v-for="(r,i) in usageRows" :key="i"><td class="px-3 py-2">{{ r.tenant }}</td><td class="px-3 py-2"><code>{{ r.model }}</code></td><td class="px-3 py-2">{{ fmtN(r.input_tokens) }}</td><td class="px-3 py-2">{{ fmtN(r.output_tokens) }}</td><td class="px-3 py-2">{{ fmtRp(r.cost_micro) }}</td><td class="px-3 py-2">{{ r.unpaid_calls || 0 }}</td></tr>
              <tr v-if="usageRows.length===0"><td colspan="6" class="px-3 py-8 text-center text-slate-500">No usage recorded this month.</td></tr></tbody></table></div>
          </div>
        </CardContent>
      </Card>

      <Card v-if="tab==='cors'">
        <CardHeader><CardTitle>CORS / active origins</CardTitle><CardDescription>Browser origins allowed by enabled tenants. Add origins in tenant Edit. Gateway same-origin is always allowed.</CardDescription></CardHeader>
        <CardContent><ul class="list-disc pl-5 space-y-1 text-sm"><li v-for="o in activeOrigins" :key="o"><code>{{ o }}</code></li><li v-if="activeOrigins.length===0" class="text-slate-500 list-none pl-0">No browser origins configured on active tenants.</li></ul></CardContent>
      </Card>
    </main>

    <Dialog :open="!!editTenant" @update:open="v => !v && (editTenant=null)">
      <DialogContent class="max-w-lg"><DialogHeader><DialogTitle>Edit tenant</DialogTitle><DialogDescription>Update tenant details, enabled state, subscription, and allowed browser origins.</DialogDescription></DialogHeader>
        <div v-if="editTenant" class="space-y-3">
          <div class="space-y-1"><Label>Name</Label><Input v-model="editTenant.name" /></div>
          <div class="space-y-1"><Label>Enabled</Label><select v-model="editTenant.enabled" class="h-10 w-full rounded-md border px-3 text-sm"><option :value="true">enabled</option><option :value="false">disabled</option></select></div>
          <div class="space-y-1"><Label>Subscription</Label><select class="h-10 w-full rounded-md border px-3 text-sm" :value="(editTenant as any)._clearSub ? '' : (editTenant.subscription?.id || '')" @change="e=>{ const v=(e.target as HTMLSelectElement).value; if(!v){ (editTenant as any)._clearSub=true; editTenant!.subscription=null } else { (editTenant as any)._clearSub=false; editTenant!.subscription=subs.find(s=>s.id===Number(v))||null } }"><option value="">(none)</option><option v-for="s in subs" :key="s.id" :value="s.id">{{ s.name }}</option></select></div>
          <div class="space-y-1"><Label>Allowed origins (one per line)</Label><Textarea :model-value="(editTenant.allowed_origins||[]).join('\n')" @update:model-value="v=>editTenant!.allowed_origins=String(v).split('\n').map(s=>s.trim()).filter(Boolean)" rows="4" /></div>
        </div>
        <DialogFooter><Button variant="outline" @click="editTenant=null">Cancel</Button><Button @click="saveTenantEdit">Save</Button></DialogFooter>
      </DialogContent>
    </Dialog>

    <Dialog :open="!!editSub" @update:open="v => !v && (editSub=null)">
      <DialogContent class="max-w-2xl"><DialogHeader><DialogTitle>Edit subscription product</DialogTitle></DialogHeader>
        <div v-if="editSub" class="space-y-3">
          <div class="rounded-md border border-sky-200 bg-sky-50 p-3 text-xs text-sky-950">IDR-first product: prepaid buys AI credits; postpaid bills usage at month end and requires a credit limit.</div>
          <div class="grid gap-3 md:grid-cols-2">
            <div class="space-y-1"><Label>Name</Label><Input v-model="editSub.name" /></div>
            <div class="space-y-1"><Label>Mode</Label><select v-model="editSub.billing_mode" class="h-10 w-full rounded-md border px-3 text-sm"><option value="prepaid">Prepaid</option><option value="postpaid_overage">Postpaid (monthly billed)</option></select></div>
            <div class="space-y-1"><Label>Monthly price (Rp)</Label><Input v-model.number="(editSub as any).monthly_price_rp" type="number" /><p class="text-[11px] text-slate-500">Fixed recurring fee.</p></div>
            <div class="space-y-1"><Label>Included AI credits</Label><Input v-model.number="editSub.included_token_credits" type="number" /><p class="text-[11px] text-slate-500">AI credits included per month.</p></div>
            <div class="space-y-1"><Label>AI credit pack price (Rp)</Label><Input v-model.number="(editSub as any).token_pack_price_rp" type="number" /><p class="text-[11px] text-slate-500">Prepaid pack price.</p></div>
            <div class="space-y-1"><Label>AI credit pack credits</Label><Input v-model.number="editSub.token_pack_credits" type="number" /><p class="text-[11px] text-slate-500">AI credits in one prepaid pack.</p></div>
            <div class="space-y-1"><Label>Overage Rp/AI credit</Label><Input v-model.number="(editSub as any).overage_price_rp_per_credit" type="number" /><p class="text-[11px] text-slate-500">Price per overage/billed AI credit.</p></div>
            <div class="space-y-1"><Label>Credit limit (AI credits)</Label><Input v-model.number="(editSub as any).overage_credit_limit" type="number" /><p class="text-[11px] text-slate-500">Required for postpaid: max unbilled AI credits before blocking.</p></div>
          </div>
        </div>
        <DialogFooter><Button variant="outline" @click="editSub=null">Cancel</Button><Button @click="saveSubEdit">Save</Button></DialogFooter>
      </DialogContent>
    </Dialog>

    <Dialog :open="!!detailTenant" @update:open="v => !v && (detailTenant=null)">
      <DialogContent class="max-w-4xl"><DialogHeader><DialogTitle>Tenant details — {{ detailTenant?.name }}</DialogTitle></DialogHeader>
        <div v-if="detailTenant" class="space-y-4">
          <div class="flex gap-2"><Button size="sm" :variant="detailTab==='usage'?'default':'outline'" @click="detailTab='usage'">Usage</Button><Button size="sm" :variant="detailTab==='webhooks'?'default':'outline'" @click="detailTab='webhooks'; loadTenantDetails()">Webhooks</Button><Button size="sm" :variant="detailTab==='alerts'?'default':'outline'" @click="detailTab='alerts'; loadTenantDetails()">Alerts</Button></div>
          <div v-if="detailTab==='usage'" class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2">Model</th><th class="px-3 py-2">In</th><th class="px-3 py-2">Out</th><th class="px-3 py-2">Cost</th><th class="px-3 py-2">Calls</th></tr></thead><tbody class="divide-y bg-white"><tr v-for="(r,i) in detailUsage" :key="i"><td class="px-3 py-2"><code>{{ r.model }}</code></td><td class="px-3 py-2">{{ fmtN(r.input_tokens) }}</td><td class="px-3 py-2">{{ fmtN(r.output_tokens) }}</td><td class="px-3 py-2">{{ fmtRp(r.cost_micro) }}</td><td class="px-3 py-2">{{ r.call_count||0 }}</td></tr><tr v-if="detailUsage.length===0"><td colspan="5" class="px-3 py-6 text-center text-slate-500">No usage this month.</td></tr></tbody></table></div>
          <div v-if="detailTab==='webhooks'" class="space-y-3">
            <div class="flex gap-2"><Input v-model="newWebhookUrl" placeholder="https://example.com/webhook" /><Button @click="addWebhook">Add webhook</Button></div>
            <div class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2">URL</th><th class="px-3 py-2">Enabled</th><th class="px-3 py-2 text-right">Action</th></tr></thead><tbody class="divide-y bg-white"><tr v-for="w in webhooks" :key="w.id"><td class="px-3 py-2"><code class="text-xs">{{ w.url }}</code></td><td class="px-3 py-2">{{ w.enabled ? 'yes':'no' }}</td><td class="px-3 py-2 text-right"><Button size="sm" variant="destructive" @click="delWebhook(w.id)">Delete</Button></td></tr><tr v-if="webhooks.length===0"><td colspan="3" class="px-3 py-6 text-center text-slate-500">No webhooks.</td></tr></tbody></table></div>
          </div>
          <div v-if="detailTab==='alerts'" class="overflow-x-auto rounded-lg border"><table class="min-w-full text-sm"><thead class="bg-slate-50 text-xs uppercase text-slate-500"><tr><th class="px-3 py-2">Event</th><th class="px-3 py-2">HTTP</th><th class="px-3 py-2">Error</th><th class="px-3 py-2">Sent</th></tr></thead><tbody class="divide-y bg-white"><tr v-for="(a,i) in alerts" :key="i"><td class="px-3 py-2"><code>{{ a.event }}</code></td><td class="px-3 py-2">{{ a.http_status || '—' }}</td><td class="px-3 py-2 text-xs">{{ a.error_msg || '' }}</td><td class="px-3 py-2 text-xs">{{ a.sent_at || '' }}</td></tr><tr v-if="alerts.length===0"><td colspan="4" class="px-3 py-6 text-center text-slate-500">No alert history.</td></tr></tbody></table></div>
        </div>
      </DialogContent>
    </Dialog>
  </div>
</template>
