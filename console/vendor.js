(function(){
  const escapeHtml = (s) => String(s == null ? "" : s)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#039;");
  const fmtMicro = (n) => "$" + ((n || 0) / 1e6).toLocaleString("en-US", { maximumFractionDigits: 2 });
  const fmtN = (n) => {
    if (n === 0) return "0";
    if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
    if (n >= 1e3) return (n / 1e3).toFixed(1) + "k";
    return String(n);
  };
  const allotmentPill = (v) => v > 0 ? '<span class="pill lim">' + escapeHtml(fmtN(v)) + '</span>' : '<span class="pill unlim">unlimited</span>';
  const tokenBar = (used, cap) => {
    if (!cap || cap <= 0) return '<span class="muted">—</span>';
    const pct = Math.min(100, Math.round(100 * (used || 0) / cap));
    const cls = pct >= 100 ? " full" : "";
    return '<div class="bar"><span class="' + cls + '" style="width:' + pct + '%"></span></div><span class="muted">' + escapeHtml(fmtN(used||0)) + " / " + escapeHtml(fmtN(cap)) + "</span>";
  };

  const store = {
    key(){ return sessionStorage.getItem("gw_admin_key") || localStorage.getItem("gw_admin_key") || ""; },
    set(k){ sessionStorage.setItem("gw_admin_key", k); localStorage.setItem("gw_admin_key", k); },
    clear(){ sessionStorage.removeItem("gw_admin_key"); localStorage.removeItem("gw_admin_key"); }
  };

  const $ = (id) => document.getElementById(id);
  let subs = [];
  let tenants = [];
  let editingId = null;
  let detailId = null;

  async function api(path, method, body){
    const opts = { method: method || "GET", headers: { "X-API-Key": store.key() } };
    if(body !== undefined){ opts.headers["Content-Type"] = "application/json"; opts.body = JSON.stringify(body); }
    const ctrl = new AbortController();
    const t = setTimeout(()=>ctrl.abort(), 15000);
    opts.signal = ctrl.signal;
    try{
      const r = await fetch(path, opts);
      clearTimeout(t);
      let data = null;
      try{ data = await r.json(); }catch(e){}
      if(r.status === 401){ logout(); throw new Error("unauthorized"); }
      if(!r.ok) throw new Error((data && data.error) || ("HTTP "+r.status));
      return data;
    }catch(e){
      clearTimeout(t);
      throw e;
    }
  }

  window.login = function(){
    store.set($("loginKey").value.trim());
    api("/api/admin/tenants").then(()=>{
      $("loginView").style.display="none"; $("appView").style.display="block"; refreshAll();
    }).catch((e)=>{ store.clear(); $("loginErr").textContent="Invalid admin key: "+e.message; });
  };
  window.logout = function(){ store.clear(); $("appView").style.display="none"; $("loginView").style.display="block"; $("loginKey").value=""; $("loginErr").textContent=""; };

  window.showTab = function(name){
    ["tenants","subs","invoices","cors"].forEach(n=>{
      $("tab"+(n==="tenants"?"Tenants":n==="subs"?"Subs":n==="invoices"?"Invoices":"CORS")).classList.toggle("active", n===name);
      $("view"+(n==="tenants"?"Tenants":n==="subs"?"Subs":n==="invoices"?"Invoices":"CORS")).style.display = n===name?"block":"none";
    });
    if(name==="invoices") loadInvoices();
    if(name==="cors") loadActiveOrigins();
  };

  const fmtAmount = (n, cur) => (cur || "IDR") + " " + ((n || 0) / 1e6).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const invoiceStatusBadge = (s) => s === "paid"
    ? '<span class="badge on">paid</span>'
    : s === "void" ? '<span class="badge off">void</span>'
    : '<span class="badge">' + escapeHtml(s || "draft") + "</span>";

  window.syncCurrencyLabels = function(){
    const cur = $("iCurrency") ? $("iCurrency").value : "IDR";
    const isIDR = cur === "IDR";
    if($("iAmountLabel")) $("iAmountLabel").textContent = "Amount (micro-" + cur + ")";
    if($("iLinesLabel")) $("iLinesLabel").textContent = "Lines — description|quantity|unit amount (micro-" + cur + "), one per line";
    if($("iAmount")) $("iAmount").placeholder = isIDR ? "400000000000" : "25000000";
    if($("iLines")) $("iLines").placeholder = isIDR ? "AI usage|1|400000000000" : "AI usage|1|25000000";
    if($("iRate")) $("iRate").disabled = !isIDR;
    if($("iCurrencyHint")) $("iCurrencyHint").textContent = isIDR
      ? "IDR is converted to the gateway's USD prepaid ledger at this fixed rate; the rate is frozen on the invoice."
      : "USD credits the gateway ledger 1:1.";
  };

  function parseInvoiceLines(text){
    return String(text || "").split("\n").map(s=>s.trim()).filter(Boolean).map((line, i)=>{
      const parts = line.split("|").map(s=>s.trim());
      if(parts.length !== 3) throw new Error("Line " + (i+1) + " must be description|quantity|unit amount");
      const qty = parseInt(parts[1], 10), unit = parseInt(parts[2], 10);
      if(!(qty > 0) || !(unit > 0)) throw new Error("Line " + (i+1) + " needs positive quantity and unit amount");
      return { description: parts[0], quantity: qty, unit_amount_micro: unit };
    });
  }

  async function loadManualInvoices(tenantList){
    const names = new Map((tenantList||[]).map(t=>[t.id, t.name||("Tenant "+t.id)]));
    try{
      const d = await api("/api/admin/invoices");
      const rows = d.data||[];
      $("manualInvoiceRows").innerHTML = rows.length
        ? rows.map(inv=>{
            const ref = escapeHtml(inv.ref);
            const usd = inv.kind === 'overage' ? (inv.settlement_amount_micro||inv.amount_micro||0) : (inv.credit_amount_micro != null ? inv.credit_amount_micro : inv.amount_micro);
            return '<tr><td><code>'+ref+'</code></td><td>'+escapeHtml(inv.tenant_name||names.get(inv.tenant_id)||("Tenant "+inv.tenant_id))+'</td><td>'+escapeHtml(inv.kind||'manual')+'</td><td>'+escapeHtml((inv.period_start||"")+(inv.period_end?" → "+inv.period_end:""))+'</td><td>'+escapeHtml(fmtAmount(inv.amount_micro, inv.currency))+'</td><td>'+escapeHtml(fmtMicro(usd))+'</td><td>'+invoiceStatusBadge(inv.status)+'</td><td>'+(inv.billing_event_id?'<code>#'+escapeHtml(inv.billing_event_id)+'</code>':'<span class="muted">—</span>')+'</td><td class="right"><button class="ghost" data-act="invprint" data-ref="'+ref+'">Print</button> '+(inv.status==="draft"?'<button class="ghost" data-act="invsend" data-ref="'+ref+'">Send</button>':'')+(inv.status==="draft"||inv.status==="sent"?' <button class="act" data-act="invpaid" data-ref="'+ref+'">'+(inv.kind==='overage'?'Mark settled':'Mark paid')+'</button> <button class="danger" data-act="invvoid" data-ref="'+ref+'">Void</button>':'')+'</td></tr>';
          }).join("")
        : '<tr><td colspan="9" class="muted">No manual invoices yet.</td></tr>';
    }catch(e){
      $("manualInvoiceRows").innerHTML = '<tr><td colspan="8" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';
    }
  }

  window.createInvoice = async function(){
    try{
      const tenantId = parseInt($("iTenant").value, 10);
      if(!(tenantId > 0)){ alert("Select a tenant."); return; }
      let ref = $("iRef").value.trim();
      if(!ref){
        ref = "INV-" + new Date().toISOString().slice(0,10).replace(/-/g,"") + "-" + Math.random().toString(36).slice(2,6).toUpperCase();
        $("iRef").value = ref;
      }
      const lines = parseInvoiceLines($("iLines").value);
      const amountRaw = $("iAmount").value.trim();
      const currency = $("iCurrency").value.trim() || "IDR";
      const body = {
        ref, tenant_id: tenantId, currency,
        period_start: $("iPeriodStart").value, period_end: $("iPeriodEnd").value,
        due_date: $("iDueDate").value, note: $("iNote").value.trim()
      };
      if(currency === "IDR"){
        const rate = parseInt($("iRate").value, 10);
        if(!(rate > 0)) throw new Error("IDR per USD must be positive.");
        body.exchange_rate = rate;
      }
      if(amountRaw) body.amount_micro = parseInt(amountRaw, 10);
      if(lines.length) body.lines = lines;
      await api("/api/admin/invoices", "POST", body);
      $("iRef").value = ""; $("iAmount").value = ""; $("iLines").value = ""; $("iNote").value = "";
      await loadInvoices();
    }catch(e){ alert(e.message); }
  };

  window.generateOverageInvoices = async function(){
    try{
      const period = ($("overagePeriod").value || "").trim();
      const body = period ? {period} : {};
      const r = await api('/api/admin/invoices/generate-overage','POST',body);
      await loadInvoices();
      alert('Generated/loaded '+((r.data||[]).length)+' overage invoices for '+(r.period||period||'previous month')+'.');
    }catch(e){ alert(e.message); }
  };

  async function printInvoice(ref){
    const win = window.open("", "_blank");
    if(!win){ alert("Popup blocked — allow popups for this console and try again."); return; }
    win.document.write('<!doctype html><html><head><title>Invoice '+escapeHtml(ref)+'</title></head><body><p>Loading invoice…</p></body></html>');
    win.document.close();
    try{
      const inv = await api("/api/admin/invoices/"+encodeURIComponent(ref));
      const cur = inv.currency || "IDR";
      const lines = (inv.lines && inv.lines.length ? inv.lines : [{description:"Billing adjustment", quantity:1, unit_amount_micro:inv.amount_micro, amount_micro:inv.amount_micro}])
        .map(l=>'<tr><td>'+escapeHtml(l.description)+'</td><td style="text-align:right">'+escapeHtml(l.quantity)+'</td><td style="text-align:right">'+escapeHtml(fmtAmount(l.unit_amount_micro,cur))+'</td><td style="text-align:right">'+escapeHtml(fmtAmount(l.amount_micro,cur))+'</td></tr>').join("");
      const html = '<!doctype html><html><head><meta charset="utf-8"><title>Invoice '+escapeHtml(inv.ref)+'</title>'+
        '<style>body{font:14px/1.5 system-ui,sans-serif;color:#111;background:#fff;margin:40px;max-width:850px}'+
        'h1{font-size:22px;margin:0 0 4px}.muted{color:#555;font-size:12px}table{width:100%;border-collapse:collapse;margin-top:20px}'+
        'th,td{padding:8px;border-bottom:1px solid #ddd;text-align:left}th{font-size:12px;text-transform:uppercase;color:#555}'+
        '.total td{font-weight:700;border-top:2px solid #111;border-bottom:none}.note{margin-top:24px;white-space:pre-wrap}'+
        '@media print{body{margin:0;max-width:none}.no-print{display:none}}</style></head><body>'+
        '<div class="no-print"><button onclick="window.print()">Print / Save as PDF</button></div>'+
        '<h1>Invoice '+escapeHtml(inv.ref)+'</h1>'+
        '<p class="muted">Status: '+escapeHtml(inv.status)+' · Issued: '+escapeHtml((inv.created_at||"").slice(0,10))+'</p>'+
        '<p><strong>'+escapeHtml(inv.tenant_name||("Tenant "+inv.tenant_id))+'</strong><br>'+
        'Billing period: '+escapeHtml(inv.period_start||"—")+' to '+escapeHtml(inv.period_end||"—")+'<br>'+
        'Due date: '+escapeHtml(inv.due_date||"—")+'</p>'+
        '<table><thead><tr><th>Description</th><th style="text-align:right">Qty</th><th style="text-align:right">Unit</th><th style="text-align:right">Amount</th></tr></thead><tbody>'+lines+'</tbody>'+
        '<tfoot><tr class="total"><td colspan="3">Total</td><td style="text-align:right">'+escapeHtml(fmtAmount(inv.amount_micro,cur))+'</td></tr></tfoot></table>'+
        (inv.currency==="IDR"?'<p class="muted">Prepaid credit: '+escapeHtml(fmtMicro(inv.credit_amount_micro||0))+
          ' at '+escapeHtml((inv.exchange_rate||0).toLocaleString("en-US"))+' IDR per USD, frozen when this invoice was created.</p>':'')+
        (inv.note?'<p class="note"><strong>Note</strong><br>'+escapeHtml(inv.note)+'</p>':'')+
        '<p class="muted">Paid invoices add prepaid balance through the gateway billing ledger. Keep this reference for reconciliation.</p></body></html>';
      win.document.open(); win.document.write(html); win.document.close();
      setTimeout(()=>{ win.focus(); win.print(); }, 250);
    }catch(e){
      win.document.body.innerHTML = '<p style="color:#b91c1c">Could not load invoice: '+escapeHtml(e.message)+'</p>';
      alert(e.message);
    }
  }

  window.invoiceAction = async function(act, ref){
    if(!ref) return;
    if(act === "invprint"){ printInvoice(ref); return; }
    try{
      if(act === "invsend") await api("/api/admin/invoices/"+encodeURIComponent(ref)+"/send", "POST");
      if(act === "invvoid" && confirm("Void invoice "+ref+"? It cannot be paid afterwards.")) await api("/api/admin/invoices/"+encodeURIComponent(ref)+"/void", "POST");
      if(act === "invpaid"){
        const tx = prompt("Payment transaction ID (optional):", "") || "";
        if(!confirm("Mark invoice "+ref+" paid? This credits the tenant exactly once.")) return;
        const body = tx ? { transaction_id: tx } : {};
        await api("/api/admin/invoices/"+encodeURIComponent(ref)+"/mark-paid", "POST", body);
      }
      await loadInvoices();
      await loadTenants();
    }catch(e){ alert(e.message); }
  };

  // Usage + billing event view for the operator. Per-model usage comes from
  // the tenants table; pending proofs are reviewed here before approval.
  async function loadInvoices(){
    $("invoiceRows").innerHTML = '<tr><td colspan="8" class="muted">Loading…</td></tr>';
    $("billingEventRows").innerHTML = '<tr><td colspan="7" class="muted">Loading…</td></tr>';
    try{
      const td = await api("/api/admin/tenants");
      const list = td.data||[];
      const sel = $("iTenant");
      if(sel) sel.innerHTML = list.map(t=>'<option value="'+escapeHtml(t.id)+'">'+escapeHtml(t.name||("Tenant "+t.id))+'</option>').join("");
      window.syncCurrencyLabels();
      const perTenant = await Promise.all(list.map(async (t)=>{
        try{
          const d = await api("/api/admin/tenants/"+t.id+"/usage-by-model");
          return (d.data||[]).map(r=>({tenant:t.name||("Tenant "+t.id), ...r}));
        }catch(e){ return [{tenant:t.name||("Tenant "+t.id), model:"error: "+e.message}]; }
      }));
      const rows = perTenant.reduce((all, part)=>all.concat(part), []);
      $("invoiceRows").innerHTML = rows.length
        ? rows.map(r=>'<tr><td>'+escapeHtml(r.tenant)+'</td><td><code>'+escapeHtml(r.model)+'</code></td><td>'+escapeHtml(fmtN(r.input_tokens||0))+'</td><td>'+escapeHtml(fmtN(r.output_tokens||0))+'</td><td>'+escapeHtml(fmtMicro(r.cost_micro||0))+'</td><td>'+escapeHtml(fmtMicro(r.attempted_cost_micro||0))+'</td><td>'+(r.unpaid_calls?'<span class="badge off">'+escapeHtml(r.unpaid_calls)+'</span>':'<span class="muted">0</span>')+'</td><td>'+escapeHtml(r.call_count||0)+'</td></tr>').join("")
        : '<tr><td colspan="8" class="muted">No usage recorded this month yet.</td></tr>';

      const ed = await api("/api/admin/billing-events");
      const names = new Map(list.map(t=>[t.id, t.name||("Tenant "+t.id)]));
      const events = ed.data||[];
      $("billingEventRows").innerHTML = events.length
        ? events.map(ev=>{
            const status = ev.status==="credited" ? '<span class="badge on">credited</span>' : '<span class="badge off">'+escapeHtml(ev.status||"pending")+'</span>';
            const act = ev.status==="pending" ? '<button class="act" onclick="approveBillingEvent('+escapeHtml(ev.id)+')">Approve</button>' : '<span class="muted">—</span>';
            return '<tr><td>'+escapeHtml(names.get(ev.tenant_id)||("Tenant "+ev.tenant_id))+'</td><td><code>'+escapeHtml(ev.external_ref)+'</code></td><td>'+escapeHtml(ev.invoice_ref||"")+'</td><td>'+escapeHtml(ev.transaction_id||"")+'</td><td>'+escapeHtml(fmtMicro(ev.amount_micro||0))+'</td><td>'+status+'</td><td>'+act+'</td></tr>';
          }).join("")
        : '<tr><td colspan="7" class="muted">No billing events yet.</td></tr>';
      await loadManualInvoices(list);
    }catch(e){
      $("invoiceRows").innerHTML = '<tr><td colspan="8" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';
      $("billingEventRows").innerHTML = '<tr><td colspan="7" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';
      $("manualInvoiceRows").innerHTML = '<tr><td colspan="8" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';
    }
  }
  window.loadInvoices = loadInvoices;

  window.approveBillingEvent = async function(id){
    if(!confirm("Approve billing event "+id+"? This credits the tenant exactly once.")) return;
    try{
      await api("/api/admin/billing-events/"+id+"/approve","POST");
      await loadInvoices();
      await loadTenants();
    }catch(e){ alert(e.message); }
  };

  // Read-only view of the effective CORS allow-list. The tenants table is the
  // source of truth: only enabled tenants contribute origins.
  async function loadActiveOrigins(){
    const d = await api("/api/admin/tenants");
    const seen = new Set(), out = [];
    (d.data||[]).forEach(t=>{
      if(!t.enabled) return;
      (t.allowed_origins||[]).forEach(o=>{
        if(o && !seen.has(o)){ seen.add(o); out.push(o); }
      });
    });
    $("activeOrigins").innerHTML = out.length
      ? out.map(o=>"<li>"+escapeHtml(o)+"</li>").join("")
      : '<li class="muted">No browser origins configured on active tenants.</li>';
  }

  async function loadSubs(){
    const d = await api("/api/admin/subscriptions");
    subs = d.data||[];
    const sel = $("tSub");
    sel.innerHTML = '<option value="">(none / unlimited)</option>' + subs.map(s=>'<option value="'+escapeHtml(s.id)+'">'+escapeHtml(s.name)+'</option>').join("");
    $("subRows").innerHTML = subs.map(s=>{
      const mode = s.billing_mode === "postpaid_overage" ? '<span class="pill lim">postpaid overage</span>' : '<span class="pill unlim">prepaid</span>';
      return '<tr><td><strong>'+escapeHtml(s.name)+'</strong></td><td>'+mode+'</td><td>'+allotmentPill(s.monthly_input_tokens)+'</td><td>'+allotmentPill(s.monthly_output_tokens)+'</td><td>'+escapeHtml(fmtMicro(s.overage_credit_limit_micro||0))+'</td><td class="right"><button class="ghost" data-act="esub" data-id="'+escapeHtml(s.id)+'">Edit</button> <button class="danger" data-act="dsub" data-id="'+escapeHtml(s.id)+'">Delete</button></td></tr>';
    }).join("");
  }
  window.loadSubs = loadSubs;

  async function loadTenants(){
    const d = await api("/api/admin/tenants");
    tenants = d.data||[];
    $("tenantRows").innerHTML = tenants.map(t=>{
      const u = t.usage_this_month||{};
      const sub = t.subscription;
      const capIn = sub?sub.monthly_input_tokens:0, capOut = sub?sub.monthly_output_tokens:0;
      const on = t.enabled?'<span class="badge on">enabled</span>':'<span class="badge off">disabled</span>';
      const subOpts = '<option value=""'+(!sub?" selected":"")+'>(none)</option>'+subs.map(s=>'<option value="'+escapeHtml(s.id)+'"'+(sub&&sub.id===s.id?" selected":"")+'>'+escapeHtml(s.name)+'</option>').join("");
      const mode = (t.billing_mode === 'postpaid_overage') ? '<span class="pill lim">postpaid overage</span>' : '<span class="pill unlim">prepaid</span>';
      const debt = (t.unbilled_postpaid_micro||0) > 0 ? '<br><span class="muted">unbilled overage '+escapeHtml(fmtMicro(t.unbilled_postpaid_micro))+'</span>' : '';
      return '<tr><td><strong>'+escapeHtml(t.name)+'</strong><br>'+on+' '+mode+'</td><td><select style="width:auto;padding:4px 6px;font-size:12px" data-act="csub" data-id="'+escapeHtml(t.id)+'">'+subOpts+'</select></td><td><div class="muted">in</div>'+tokenBar(u.input_tokens,capIn)+'<div class="muted" style="margin-top:6px">out</div>'+tokenBar(u.output_tokens,capOut)+'</td><td><strong>'+escapeHtml(fmtMicro(t.balance_micro))+'</strong><br><span class="muted">'+escapeHtml(fmtMicro(u.cost_micro))+' used</span>'+debt+'</td><td class="right"><button class="ghost" data-act="showkey" data-id="'+escapeHtml(t.id)+'">Show key</button> <button class="ghost" data-act="top" data-id="'+escapeHtml(t.id)+'">Credit tokens</button> <button class="ghost" data-act="regen" data-id="'+escapeHtml(t.id)+'">Regenerate key</button> <button class="ghost" data-act="edit" data-id="'+escapeHtml(t.id)+'">Edit</button> <button class="ghost" data-act="detail" data-id="'+escapeHtml(t.id)+'">Details</button></td></tr>';
    }).join("");
  }
  window.loadTenants = loadTenants;

  window.createTenant = async function(){
    const name = $("tName").value.trim(); if(!name){alert("name required");return;}
    const body = {name, balance_micro: parseInt($("tBalance").value||"0",10)};
    const sid = parseInt($("tSub").value,10); if(sid) body.subscription_id = sid;
    const r = await api("/api/admin/tenants","POST",body);
    $("tName").value=""; showKeyFor(r.name||name, r.key); await loadTenants();
  };

  // showKeyFor presents a tenant key in the banner above the table. It is used
  // for both freshly generated keys and keys revealed later with "Show key".
  function showKeyFor(name, key){
    $("newKeyTitle").textContent = "API key — " + name;
    $("newKeyValue").textContent = key || "(no key returned)";
    $("newKeyBanner").style.display = "block";
    $("newKeyBanner").scrollIntoView({behavior:"smooth", block:"center"});
  }

  // copyKey prefers the async clipboard API but falls back to execCommand:
  // navigator.clipboard only exists in secure contexts (HTTPS or localhost),
  // and the console is normally served over plain HTTP from a LAN address.
  window.copyKey = async function(btn){
    const el = $("newKeyValue");
    const text = el.textContent || "";
    if(!text || text === "(no key returned)"){ alert("Nothing to copy."); return; }
    let ok = false;
    try{
      if(navigator.clipboard && window.isSecureContext){
        await navigator.clipboard.writeText(text);
        ok = true;
      }
    }catch(e){ ok = false; }
    if(!ok){
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.top = "-1000px";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      ta.setSelectionRange(0, text.length);
      try{ ok = document.execCommand("copy"); }catch(e){ ok = false; }
      document.body.removeChild(ta);
    }
    if(ok){
      btn.textContent = "Copied!";
    } else {
      // Last resort: select the key so the operator can press Ctrl/Cmd+C.
      const range = document.createRange();
      range.selectNodeContents(el);
      const sel = window.getSelection();
      sel.removeAllRanges();
      sel.addRange(range);
      btn.textContent = "Press Ctrl+C";
    }
    setTimeout(()=>{ btn.textContent = "Copy"; }, 1500);
  };

  window.showTenantKey = async function(id){
    const t = tenants.find(x=>x.id===id);
    try{
      const r = await api("/api/admin/tenants/"+id+"/key");
      showKeyFor(r.name || (t?t.name:("Tenant "+id)), r.key);
    }catch(e){ alert(e.message); }
  };
  window.createSub = async function(){
    const name = $("sName").value.trim(); if(!name){alert("name required");return;}
    await api("/api/admin/subscriptions","POST",{
      name,
      billing_mode: $("sMode").value || "prepaid",
      monthly_input_tokens: parseInt($("sIn").value||"0",10),
      monthly_output_tokens: parseInt($("sOut").value||"0",10),
      monthly_fee_micro: parseInt($("sFee").value||"0",10),
      overage_credit_limit_micro: parseInt($("sOverLimit").value||"0",10)
    });
    $("sName").value=""; $("sFee").value="0"; $("sOverLimit").value="0"; await refreshAll();
  };

  function refreshAll(){ loadSubs().then(loadTenants); }
  window.refreshAll = refreshAll;

  document.addEventListener("click", (e)=>{
    const btn = e.target.closest("button[data-act]");
    if(!btn) return;
    const act = btn.dataset.act, id = parseInt(btn.dataset.id,10);
    if(act && act.indexOf("inv") === 0){ invoiceAction(act, btn.dataset.ref); return; }
    if(act==="top") tokenPurchase(id);
    if(act==="showkey") showTenantKey(id);
    if(act==="regen") regenKey(id);
    if(act==="edit") editTenant(id);
    if(act==="detail") openTenantDetails(id);
    if(act==="esub") editSub(id);
    if(act==="dsub") delSub(id);
  });
  document.addEventListener("change", (e)=>{
    const sel = e.target.closest("select[data-act='csub']");
    if(sel){ changeTenantSub(parseInt(sel.dataset.id,10), sel.value); }
  });

  async function changeTenantSub(id,val){ const body = val===""?{clear_subscription:true}:{subscription_id:parseInt(val,10)}; try{await api("/api/admin/tenants/"+id,"PUT",body); await loadTenants();}catch(ex){alert(ex.message);} }
  function tokenPurchase(id){ const t=tenants.find(x=>x.id===id); const amt=prompt("Credit token purchase for "+(t?t.name:id)+" (micro-USD, 1,000,000 = $1.00):","1000000"); if(amt===null)return; const n=parseInt(amt,10); if(!(n>0)){alert("amount_micro must be positive");return;} const key=(window.crypto&&crypto.randomUUID)?crypto.randomUUID():("console-"+Date.now()+"-"+Math.random().toString(36).slice(2)); api("/api/admin/tenants/"+id+"/token-purchases","POST",{amount_micro:n,idempotency_key:key}).then(loadTenants).catch(ex=>alert(ex.message)); }
  async function regenKey(id){ const t=tenants.find(x=>x.id===id); if(!confirm("Regenerate API key for "+(t?t.name:id)+"? The current key stops working immediately."))return; const r=await api("/api/admin/tenants/"+id+"/regenerate-key","POST"); showKeyFor(r.name||(t?t.name:("Tenant "+id)), r.key); await loadTenants(); }
  function editTenant(id){ editingId=id; const t=tenants.find(x=>x.id===id); $("eName").value=t.name; $("eEnabled").value=String(t.enabled); $("eOrigins").value=(t.allowed_origins||[]).join("\n"); const sel=$("eSub"); sel.innerHTML='<option value="">(none / unlimited)</option>'+subs.map(s=>'<option value="'+escapeHtml(s.id)+'"'+(t.subscription&&t.subscription.id===s.id?" selected":"")+'>'+escapeHtml(s.name)+'</option>').join(""); $("editModal").classList.add("open"); }
  window.closeModal = function(){ $("editModal").classList.remove("open"); editingId=null; };
  window.saveTenant = async function(){ if(!editingId)return; const body={name:$("eName").value.trim(),enabled:$("eEnabled").value==="true"}; const sid=$("eSub").value; if(sid==="") body.clear_subscription=true; else body.subscription_id=parseInt(sid,10); body.allowed_origins=$("eOrigins").value.split("\n").map(s=>s.trim()).filter(Boolean); await api("/api/admin/tenants/"+editingId,"PUT",body); closeModal(); await loadTenants(); };
  function editSub(id){ const s=subs.find(x=>x.id===id); $("eSubName").value=s.name; $("eSubMode").value=s.billing_mode||"prepaid"; $("eSubIn").value=s.monthly_input_tokens; $("eSubOut").value=s.monthly_output_tokens; $("eSubFee").value=s.monthly_fee_micro||0; $("eSubOverLimit").value=s.overage_credit_limit_micro||0; editingId=id; $("editSubModal").classList.add("open"); }
  window.closeSubModal = function(){ $("editSubModal").classList.remove("open"); editingId=null; };
  window.saveSub = function(){ if(!editingId)return; api("/api/admin/subscriptions/"+editingId,"PUT",{name:$("eSubName").value.trim(),billing_mode:$("eSubMode").value,monthly_input_tokens:parseInt($("eSubIn").value,10)||0,monthly_output_tokens:parseInt($("eSubOut").value,10)||0,monthly_fee_micro:parseInt($("eSubFee").value,10)||0,overage_credit_limit_micro:parseInt($("eSubOverLimit").value,10)||0}).then(()=>{closeSubModal();refreshAll();}).catch(ex=>alert(ex.message)); };
  async function delSub(id){ if(!confirm("Delete subscription class "+id+"?"))return; await api("/api/admin/subscriptions/"+id,"DELETE"); await refreshAll(); }

  window.showDetailTab = function(name){ ["usage","webhooks","alerts"].forEach(n=>{$("tab"+n.charAt(0).toUpperCase()+n.slice(1)).classList.toggle("active",n===name); $("detail"+n.charAt(0).toUpperCase()+n.slice(1)).style.display=n===name?"block":"none";}); if(name==="usage") loadDetailUsage(); if(name==="webhooks") loadDetailWebhooks(); if(name==="alerts") loadDetailAlerts(); };
  window.openTenantDetails = async function(id){ detailId=id; const t=tenants.find(x=>x.id===id); $("detailTenantName").textContent="Tenant: "+(t?t.name:id); $("detailModal").classList.add("open"); showDetailTab("usage"); };
  window.closeDetailModal = function(){ $("detailModal").classList.remove("open"); detailId=null; };
  async function loadDetailUsage(){ if(!detailId)return; $("detailModelRows").innerHTML='<tr><td colspan="5" class="muted">Loading…</td></tr>'; try{const d=await api("/api/admin/tenants/"+detailId+"/usage-by-model"); const rows=d.data||[]; if(rows.length===0){$("detailModelRows").innerHTML='<tr><td colspan="5" class="muted">No usage recorded this month yet.</td></tr>';return;} $("detailModelRows").innerHTML=rows.map(r=>'<tr><td><code>'+escapeHtml(r.model)+'</code></td><td>'+escapeHtml(fmtN(r.input_tokens||0))+'</td><td>'+escapeHtml(fmtN(r.output_tokens||0))+'</td><td>'+escapeHtml(fmtMicro(r.cost_micro||0))+'</td><td>'+escapeHtml(r.call_count||0)+'</td></tr>').join("");}catch(e){$("detailModelRows").innerHTML='<tr><td colspan="5" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';} }
  async function loadDetailWebhooks(){ if(!detailId)return; $("detailWebhookRows").innerHTML='<tr><td colspan="4" class="muted">Loading…</td></tr>'; try{const d=await api("/api/admin/tenants/"+detailId+"/webhooks"); const rows=d.data||[]; if(rows.length===0){$("detailWebhookRows").innerHTML='<tr><td colspan="4" class="muted">No webhooks registered.</td></tr>';return;} $("detailWebhookRows").innerHTML=rows.map(h=>'<tr><td><code class="mono">'+escapeHtml(h.url)+'</code></td><td><span class="muted">— stored in DB —</span></td><td>'+(h.enabled?'<span class="badge on">enabled</span>':'<span class="badge off">disabled</span>')+'</td><td class="right"><button class="danger" data-act="dwh" data-id="'+escapeHtml(h.id)+'">Delete</button></td></tr>').join("");}catch(e){$("detailWebhookRows").innerHTML='<tr><td colspan="4" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';} }
  async function loadDetailAlerts(){ if(!detailId)return; $("detailAlertRows").innerHTML='<tr><td colspan="4" class="muted">Loading…</td></tr>'; try{const d=await api("/api/admin/tenants/"+detailId+"/alerts"); const rows=d.data||[]; if(rows.length===0){$("detailAlertRows").innerHTML='<tr><td colspan="4" class="muted">No alert history.</td></tr>';return;} $("detailAlertRows").innerHTML=rows.map(r=>'<tr><td><code>'+escapeHtml(r.event)+'</code></td><td>'+(r.http_status?escapeHtml(r.http_status):'<span class="muted">—</span>')+'</td><td>'+(r.error_msg?'<span class="muted">'+escapeHtml(r.error_msg)+'</span>':'')+'</td><td><span class="muted">'+escapeHtml(r.sent_at||'')+'</span></td></tr>').join("");}catch(e){$("detailAlertRows").innerHTML='<tr><td colspan="4" class="muted">Error: '+escapeHtml(e.message)+'</td></tr>';} }
  window.addWebhook = async function(){ if(!detailId)return; const url=$("newWebhookUrl").value.trim(); if(!url){alert("URL required");return;} try{const r=await api("/api/admin/tenants/"+detailId+"/webhooks","POST",{url}); if(r&&r.secret) alert("Webhook registered. Secret (save now):\n\n"+r.secret); $("newWebhookUrl").value=""; await loadDetailWebhooks();}catch(e){alert(e.message);} };
  document.addEventListener("click",(e)=>{const btn=e.target.closest("button[data-act='dwh']"); if(btn){ const id=parseInt(btn.dataset.id,10); if(confirm("Delete webhook "+id+"?")) api("/api/admin/webhooks/"+id,"DELETE").then(loadDetailWebhooks).catch(ex=>alert(ex.message)); }});

  if(store.key()){
    api("/api/admin/tenants").then(()=>{
      $("loginView").style.display="none"; $("appView").style.display="block"; refreshAll();
    }).catch(()=>{ store.clear(); });
  }
})();
