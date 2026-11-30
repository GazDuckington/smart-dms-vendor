export interface Subscription {
  id: number
  name: string
  monthly_input_tokens?: number
  monthly_output_tokens?: number
  billing_mode: 'prepaid' | 'postpaid_overage' | string
  currency?: string
  monthly_price_micro?: number
  included_token_credits?: number
  token_pack_price_micro?: number
  token_pack_credits?: number
  overage_price_micro_per_credit?: number
  monthly_fee_micro?: number
  token_price_micro_per_million?: number
  overage_credit_limit_micro?: number
  overage_credit_limit_token_micro?: number
}

export interface Tenant {
  id: number
  name: string
  key?: string
  enabled: boolean
  balance_micro: number
  balance_token_micro?: number
  billing_mode?: string
  subscription?: Subscription | null
  allowed_origins?: string[]
  usage_this_month?: { input_tokens: number; output_tokens: number; cost_micro: number; attempted_cost_micro?: number; unpaid_calls?: number }
  unbilled_postpaid_micro?: number
  unbilled_postpaid_token_micro?: number
}

export interface InvoiceLine { description: string; quantity: number; unit_amount_micro: number; amount_micro?: number }
export interface Invoice {
  ref: string
  tenant_id: number
  tenant_name?: string
  kind?: string
  status: string
  currency?: string
  amount_micro: number
  credit_amount_micro?: number
  token_credits_micro?: number
  exchange_rate?: number
  period_start?: string
  period_end?: string
  due_date?: string
  note?: string
  billing_event_id?: number
  lines?: InvoiceLine[]
  created_at?: string
}
export interface BillingEvent {
  id: number
  tenant_id: number
  external_ref: string
  kind?: string
  invoice_ref?: string
  transaction_id?: string
  proof_url?: string
  amount_micro: number
  token_credits_micro?: number
  status: string
  note?: string
  created_at?: string
  credited_at?: string
}
