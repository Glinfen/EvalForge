"use strict";
const byId = id => document.getElementById(id);
const labels = {prepared:"待验收",verified:"已验证",disabled:"已禁用",unregistered:"未登记证据",configured:"已配置",unconfigured:"未配置",unknown:"未知",ready:"通过",not_ready:"未通过",fresh:"有效",stale:"已过期",unavailable:"无匹配记录",reachable:"执行环境可达",unreachable:"执行环境不可达",not_applicable:"不适用",enforced:"可强制",estimated:"仅估算",unsupported:"不支持",fake:"模拟",real:"真实"};
const label = value => labels[value] || value;
const time = value => value ? new Date(value).toLocaleString() : "未检查";
function node(tag,text,cls){const el=document.createElement(tag);el.textContent=text;if(cls)el.className=cls;return el;}
function reset(){for(const id of ["profiles","datasets","evaluators"])byId(id).replaceChildren();byId("empty-profiles").textContent="尚未加载配置。";byId("empty-datasets").textContent="尚未加载题集。";byId("deployment-purpose").textContent="加载目录后显示部署用途。";}
let pending;
byId("clear").addEventListener("click",()=>{pending?.abort();pending=null;byId("token").value="";reset();byId("status").textContent="已清除访问令牌和目录内容。";});
byId("access-form").addEventListener("submit",async event=>{
 event.preventDefault();pending?.abort();const controller=new AbortController();pending=controller;
 byId("status").textContent="正在读取目录…";
 try{
  const response=await fetch("/api/v2/catalog",{headers:{Authorization:"Bearer "+byId("token").value},cache:"no-store",signal:controller.signal});
  if(!response.ok)throw new Error(response.status===401?"访问令牌无效，请重新输入。":"目录暂时不可用，请检查服务状态。");
  const catalog=await response.json();if(pending!==controller)return;reset();
  byId("deployment-purpose").textContent=catalog.deployment_purpose==="acceptance"?"验收部署：仅供固定清单验收，不能用于日常运行。":"日常部署：只允许已验证模板。";
  for(const p of catalog.profiles){const row=node("tr","");const identity=node("td","");identity.append(node("strong",p.name+" · "+p.revision),node("p",p.agent_kind+" / "+label(p.source_kind)),node("p",p.model||"固定模拟结果","muted"));
   const prep=node("td","");prep.append(node("strong",label(p.preparation_state),p.ready?"ready":"blocked"),node("p",time(p.preparation_checked_at),"muted"),node("p",label(p.connectivity)));
   const health=node("td","");health.append(node("p","凭据："+label(p.credential_state)),node("p","资源："+label(p.resource_state)),node("p","worker："+label(p.readiness_state)),node("p",time(p.readiness_checked_at),"muted"));
   const capability=node("td","");capability.append(node("p","时间："+label(p.budget_enforcement.time)),node("p","金额："+label(p.budget_enforcement.cost)),node("p","Token："+label(p.budget_enforcement.tokens)),node("p","实时轨迹："+(p.capabilities.live_trace?"支持":"不支持")));
   const advice=node("td","");advice.append(node("strong",p.ready?"日常运行检查通过":"需要处理",p.ready?"ready":"blocked"));for(const item of [...p.disabled_reasons,...p.warnings])advice.append(node("p",item.message));row.append(identity,prep,health,capability,advice);byId("profiles").append(row);
  }
  byId("empty-profiles").textContent=catalog.profiles.length?"":"没有已登记配置，请管理员完成准备。";
  for(const d of catalog.datasets)byId("datasets").append(node("li",d.name+" · "+d.revision+"（"+d.case_ids.length+" 道题）"));
  byId("empty-datasets").textContent=catalog.datasets.length?"":"没有已登记题集，请管理员导入固定版本。";
  for(const e of catalog.evaluators)byId("evaluators").append(node("li",e.name+" · "+e.revision+(e.uses_model?"（使用模型）":"（无模型）")));
  byId("instructions").replaceChildren(...catalog.instructions.map(text=>node("li",text)));
  byId("status").textContent="检查时间："+time(catalog.checked_at)+"。预检不预留资源。";
 }catch(error){if(error.name!=="AbortError"&&pending===controller){reset();byId("status").textContent=error.message;}}
});
