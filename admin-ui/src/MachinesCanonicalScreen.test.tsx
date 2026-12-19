import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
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

it("shows one machine tab for verified local siblings and retains instance task links", async () => {
 const physical = "p" + "a".repeat(64);
 const rows = [
  { id: "pin-one", target: "shell:one", name: "First executor", physical },
  { id: "pin-two", target: "shell:two", name: "Second executor", physical },
  { id: "pin-other", target: "shell:other", name: "Different machine", physical: "p" + "b".repeat(64) },
  { id: "pin-legacy", target: "shell:legacy", name: "Legacy executor" },
  { id: "pin-unverified", target: "shell:unverified", name: "Unverified executor", physical, verified: false },
 ];
 vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
  const path = String(input);
  if (path === "/admin/api/machines") return response({
   schema: "gptadmin.machines/v1",
   target_to_machine: Object.fromEntries(rows.map(({target,id}) => [target, id])),
   machines: rows.map(row => ({ machine_id: row.id, physical_machine_id: row.physical, name: row.name,
    hostname: "shared-host.local", status: "online", identity_verified: row.verified !== false, primary_target: row.target,
    primary_available: true, aliases: [{target: row.target}], targets: [row.target], children: [] })),
  });
  if (path === "/admin/api/filesystem-roots") return response({});
  if (path === "/admin/api/access-profiles?tool_tree=1") return response({ sources: [], truncated: false, default_root_tools: [], eligible_default_root_tools: [] });
  if (path.startsWith("/admin/api/jobs?")) return response({ schema: "gptadmin.jobs/v2", tasks: [], total: 0, complete: true, coverage: { scope: "node_task_ledger", complete: true, active:{total:0,complete:true},queued:{total:0,complete:true},history:{total:0,complete:true} } });
  throw new Error("Unexpected request " + path);
 });
 window.history.replaceState(null, "", "#agents?machine_id=pin-two");
 render(<MachinesScreen/>);
 expect(await screen.findByRole("tab", {name: /shared-host.local/})).toHaveAttribute("aria-selected", "true");
 expect(screen.getAllByRole("tab")).toHaveLength(4);
 expect(screen.getByRole("tab", {name: /Different machine/})).toBeInTheDocument();
 expect(screen.getByRole("tab", {name: /Legacy executor/})).toBeInTheDocument();
 expect(screen.getByRole("tab", {name: /Unverified executor/})).toBeInTheDocument();
 expect(screen.getByRole("button", {name: /Second executor/})).toHaveAttribute("aria-pressed", "true");
 expect(screen.getByRole("link", {name: "Все задачи"})).toHaveAttribute("href", "#jobs?machine_id=pin-two");
 fireEvent.click(screen.getByRole("button", {name: /First executor/}));
 expect(screen.getByRole("link", {name: "Все задачи"})).toHaveAttribute("href", "#jobs?machine_id=pin-one");
 expect(window.location.hash).toBe("#agents?machine_id=pin-one");
});

it("edits a persisted machine alias without changing its hostname or task identity", async () => {
 let alias = "";
 let revision = 0;
 const writes: unknown[] = [];
 vi.spyOn(globalThis,"fetch").mockImplementation(async(input,init)=>{
  const path=String(input);
  if(path==="/admin/api/machine-display" && init?.method==="PUT"){
   const value=JSON.parse(String(init.body));
   writes.push(value);
   expect(value).toEqual({action:"rename",machine_id:"pin-active",alias:"Мой Mac",revision:0});
   alias=value.alias;
   revision++;
   return response({revision});
  }
  if(path==="/admin/api/machines")return response({schema:"gptadmin.machines/v1",display_revision:revision,machines:[{
   machine_id:"pin-active",name:"Active machine",hostname:"renamed-host.local",display_alias:alias,
   primary_target:"shell:active",primary_available:true,identity_verified:true,status:"online",targets:["shell:active"],children:[],
  }],target_to_machine:{"shell:active":"pin-active"}});
  if(path==="/admin/api/filesystem-roots")return response({});
  if(path==="/admin/api/access-profiles?tool_tree=1")return response({sources:[],truncated:false,default_root_tools:[],eligible_default_root_tools:[]});
  if(path.startsWith("/admin/api/jobs?"))return response({schema:"gptadmin.jobs/v2",tasks:[],total:0,complete:true,coverage:{scope:"node_task_ledger",complete:true,active:{total:0,complete:true},queued:{total:0,complete:true},history:{total:0,complete:true}}});
  throw new Error("Unexpected request "+path);
 });
 const {unmount}=render(<MachinesScreen/>);
 await screen.findByRole("tab",{name:/Active machine/});
 fireEvent.change(screen.getByRole("textbox",{name:"Алиас машины"}),{target:{value:"Мой Mac"}});
 fireEvent.click(screen.getByRole("button",{name:"Сохранить алиас"}));
 expect(await screen.findByRole("tab",{name:/Мой Mac/})).toBeInTheDocument();
 expect(screen.getByText("renamed-host.local")).toBeInTheDocument();
 expect(screen.getByRole("link",{name:"Все задачи"})).toHaveAttribute("href","#jobs?machine_id=pin-active");
 unmount();
 render(<MachinesScreen/>);
 expect(await screen.findByRole("tab",{name:/Мой Mac/})).toBeInTheDocument();
 expect(writes).toHaveLength(1);
});
