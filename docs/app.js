"use strict";
const el=id=>document.getElementById(id);
let connection=null, docs=[], selected=new Set(), revision=0, pendingRefresh=false, activeController=null;
const pageOrigin=location.origin;
const isLoopback=host=>["127.0.0.1","localhost","[::1]"].includes(host);
if(!location.hostname.endsWith(".github.io")&&(location.protocol==="https:"||isLoopback(location.hostname)))el("backend").value=pageOrigin;
function node(tag,text,cls){const e=document.createElement(tag);e.textContent=text;if(cls)e.className=cls;return e;}
function status(id,text){el(id).textContent=text;}
function parseOrigin(raw){
 const u=new URL(raw);
 if(u.username||u.password||u.pathname!=="/"||u.search||u.hash||!(u.protocol==="https:"||(u.origin===pageOrigin&&isLoopback(u.hostname)&&u.protocol==="http:")))throw Error("Use an exact HTTPS backend origin (HTTP only for local development).");
 return u.origin;
}
async function request(c,path,options={}){
 if(connection!==c)throw Error("Workspace disconnected.");
 const headers=new Headers(options.headers);
 if(c.token)headers.set("Authorization","Bearer "+c.token);
 const r=await fetch(c.origin+path,{...options,headers,cache:"no-store",credentials:"omit",redirect:"error",signal:options.signal||c.signal});
 if(connection!==c)throw Error("Workspace disconnected.");
 if(r.status===204)return null;
 const data=await r.json();
 if(!r.ok)throw Error(typeof data.error==="string"?data.error:"Request failed.");
 return data;
}
function disconnect(){
 revision++;if(activeController)activeController.abort();activeController=null;
 connection=null;docs=[];selected.clear();pendingRefresh=false;
 el("token").value="";el("file").value="";el("question").value="";
 el("documents").replaceChildren();el("answer-text").textContent="";el("sources").replaceChildren();el("trace").replaceChildren();
 el("answer").hidden=true;el("workspace").hidden=true;
 status("connection-status","Not connected.");status("ask-status","");status("upload-status","");
}
el("disconnect").onclick=disconnect;
el("connect").onsubmit=async e=>{
 e.preventDefault();
 const originText=el("backend").value,tokenText=el("token").value;
 disconnect();
 let c;
 try {
  const origin=parseOrigin(originText);
  if(origin!==pageOrigin&&!tokenText)throw Error("A remote backend requires its workspace token.");
  activeController=new AbortController();
  c={origin,token:tokenText,signal:activeController.signal};connection=c;
  status("connection-status","Connecting…");
  const data=await request(c,"/api/status");
  if(typeof data.mode!=="string"||!data.daily_calls)throw Error("Invalid workspace response.");
  if(connection!==c)return;
  el("workspace").hidden=false;
  status("connection-status",data.mode.startsWith("mock")?"Connected • extractive mock mode, no AI calls":"Connected • open-weight hosted free mode");
  await refresh();
 }catch(e){if(connection===c||!connection){disconnect();status("connection-status",e.message);}}
};
function render(){
 const list=el("documents");list.replaceChildren();
 if(!docs.length)list.append(node("p","No documents yet.","fine"));
 for(const d of docs){
  const wrap=node("article","","document"),info=node("div","");
  const label=node("label",""),box=node("input","");
  box.type="checkbox";box.disabled=d.status!=="ready";box.checked=selected.has(d.id);
  box.onchange=()=>{if(box.checked)selected.add(d.id);else selected.delete(d.id);};
  label.append(box,node("span",d.name));info.append(label,node("span",d.status+" · attempts "+d.attempts,"badge"));
  if(d.error)info.append(node("p",d.error,"fine"));
  const del=node("button","Delete","secondary");del.type="button";del.onclick=async()=>{
   if(!confirm("Delete this document and its indexed passages?"))return;
   const c=connection;
   try{await request(c,"/api/documents/"+d.id,{method:"DELETE"});selected.delete(d.id);revision++;el("answer").hidden=true;el("answer-text").textContent="";el("sources").replaceChildren();el("trace").replaceChildren();await refresh();}
   catch(e){if(connection===c)status("upload-status",e.message);}
  };
  wrap.append(info,del);list.append(wrap);
 }
}
async function refresh(){
 const c=connection;if(!c||pendingRefresh)return;pendingRefresh=true;
 try{
  const [d,u]=await Promise.all([request(c,"/api/documents"),request(c,"/api/status")]);
  if(connection!==c)return;
  if(!Array.isArray(d.documents))throw Error("Invalid document listing.");
  docs=d.documents;selected=new Set([...selected].filter(id=>docs.some(d=>d.id===id&&d.status==="ready")));
  render();status("usage",u.mode+" · Chat calls "+u.daily_calls.chat+" / "+u.limits.chat+" · Embedding calls "+u.daily_calls.embed+" / "+u.limits.embed);
 }catch(e){if(connection===c)status("upload-status","Refresh failed: "+e.message);}
 finally{if(connection===c)pendingRefresh=false;}
}
el("refresh").onclick=refresh;
el("upload").onsubmit=async e=>{
 e.preventDefault();const c=connection,f=el("file").files[0];if(!c||!f)return;
 if(f.size===0||f.size>2*1024*1024){status("upload-status","Select a nonempty file up to 2 MiB.");return;}
 const b=new FormData();b.append("file",f);el("upload-btn").disabled=true;
 status("upload-status","Uploading to your private backend…");
 try{
  const d=await request(c,"/api/documents",{method:"POST",body:b});
  if(connection!==c)return;
  status("upload-status",d.reused?"Existing document reused.":"Queued for indexing. Refresh to see progress.");
  el("file").value="";await refresh();
 }catch(e){if(connection===c)status("upload-status",e.message);}
 finally{el("upload-btn").disabled=false;}
};
el("ask").onsubmit=async e=>{
 e.preventDefault();const c=connection,q=el("question").value.trim(),ids=[...selected];if(!c||!q||!ids.length){status("ask-status","Select ready documents and enter a question.");return;}
 if(new TextEncoder().encode(q).length>1200){status("ask-status","Question exceeds 1200 UTF-8 bytes.");return;}
 const rev=++revision;el("ask-btn").disabled=true;el("answer").hidden=true;status("ask-status","Retrieving evidence and running read-only tools…");
 try{
  const a=await request(c,"/api/ask",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({question:q,document_ids:ids})});
  if(connection!==c||revision!==rev)return;
  if(typeof a.answer!=="string"||!Array.isArray(a.sources)||!Array.isArray(a.trace))throw Error("Invalid answer.");
  el("answer-text").textContent=a.answer;el("sources").replaceChildren();el("trace").replaceChildren();
  for(const p of a.sources){const d=node("details","","source");d.append(node("summary",p.name+" · page/section "+p.page),node("p",p.text));el("sources").append(d);}
  if(!a.sources.length)el("sources").append(node("p","No source-backed answer.","fine"));
  for(const t of a.trace)el("trace").append(node("li",t.tool+" · "+t.ms+" ms · "+t.result_count+" passages"));
  el("answer").hidden=false;status("ask-status","Answer ready.");await refresh();
 }catch(e){if(connection===c)status("ask-status",e.message);}
 finally{el("ask-btn").disabled=false;}
};
setInterval(()=>{if(connection&&!document.hidden&&docs.some(d=>["queued","processing"].includes(d.status)))refresh();},3000);
