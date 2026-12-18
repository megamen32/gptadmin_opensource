import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import MachinesScreen from "./MachinesScreen";
afterEach(()=>{cleanup();window.history.replaceState(null,"","#agents");vi.restoreAllMocks();});
const response=(body:object)=>new Response(JSON.stringify(body),{status:200,headers:{"Content-Type":"application/json"}});
it("reads cached canonical machines without POST discovery and keeps historic identity non-actionable",async()=>{
 const paths:string[]=[];
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input,init)=>{
  const path=String(input);paths.push(path);
  if(init?.method==="POST")throw new Error("Machine view executed POST");
  if(path==="/admin/api/machines")return response({schema:"gptadmin.machines/v1",machines:[{machine_id:"physical-history",name:"Historical machine",hostname:"renamed-host.local",primary_target:"shell:reused",primary_available:false,identity_verified:true,status:"offline",last_seen:1700000000,aliases:[{target:"shell:reused",status:"offline"}],targets:[],children:[],counts:{configured:null,enabled:null,registered:0,ready:0,failed:0,auth_required:0},counts_complete:{configured:false,enabled:false,registered:true,ready:false,failed:false,auth_required:false},catalog:{complete:false,fresh:false}}],target_to_machine:{},coverage:{complete:true}});
  if(path==="/admin/api/access-profiles?tool_tree=1")return response({sources:[],truncated:false,default_root_tools:[],eligible_default_root_tools:[]});
  if(path.startsWith("/admin/api/jobs?"))return response({schema:"gptadmin.jobs/v2",tasks:[],total:0,complete:true,coverage:{scope:"node_task_ledger",complete:true,active:{total:0,complete:true},queued:{total:0,complete:true},history:{total:0,complete:true}}});
  throw new Error("Unexpected request "+path);
 });
 render(<MachinesScreen/>);
 expect(await screen.findByRole("tab",{name:/Historical machine/})).toBeInTheDocument();
 expect(screen.getByText("renamed-host.local")).toBeInTheDocument();
 expect(screen.getByRole("button",{name:"Измерить ресурсы"})).toBeDisabled();
 expect(screen.getByRole("button",{name:/Добавить MCP/})).toBeDisabled();
 expect(screen.getByRole("link",{name:"Все задачи"})).toHaveAttribute("href","#jobs?machine_id=physical-history");
 expect(screen.getByText("Настроены: нет данных")).toBeInTheDocument();
 expect(paths).not.toContain("/admin/api/filesystem-roots");
 expect(fetchMock.mock.calls.some(([,init])=>init?.method==="POST")).toBe(false);
});
