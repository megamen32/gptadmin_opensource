import { describe, expect, it } from "vitest";
import { parseMachineOverview, machineForTarget, mergeMachineMcps } from "./machineData";
import { connectionInventory } from "./connectionData";
import { overviewFleet, overviewRunning } from "./overviewData";
import type { AccessInventory } from "./api";

const fixture = {
 schema: "gptadmin.machines/v1", observed_at: 1700000100,
 machines: [
  { machine_id: "h-physical-a", name: "same-host", identity_verified: true, primary_target: "shell:renamed", primary_available: true, status: "online", status_source: "authenticated_membership", last_seen: 1700000000,
    aliases: [{target:"shell:old",status:"offline"},{target:"shell:renamed",status:"online"}], targets:["shell:renamed","file:renamed","legacy-child"], catalog:{complete:false,fresh:false},
    counts:{configured:null,enabled:null,registered:1,ready:0,failed:0,auth_required:0}, counts_complete:{registered:true,configured:false,enabled:false,ready:false,failed:false,auth_required:false},
    children:[{machine_id:"h-physical-a",target:"legacy-child",ref:"legacy",name:"Legacy",parent_target:"shell:renamed",registered:true,configured:false,status:"unknown"}] },
  {machine_id:"h-physical-b",name:"same-host",identity_verified:true,primary_target:"shell:other",primary_available:true,status:"online",targets:["shell:other"],aliases:[],children:[],catalog:{complete:true,fresh:true},counts:{configured:0,enabled:0,registered:0,ready:0,failed:0,auth_required:0},counts_complete:{configured:true,enabled:true,registered:true,ready:true,failed:true,auth_required:true}},
 ],
 target_to_machine:{"shell:renamed":"h-physical-a","file:renamed":"h-physical-a","legacy-child":"h-physical-a","shell:other":"h-physical-b"},
 targets:[{server_id:"hub"},{server_id:"shell:renamed"},{server_id:"file:renamed"},{server_id:"legacy-child",parent_server_id:"shell:renamed"},{server_id:"shell:other"}],
 coverage:{complete:true,target_catalog_complete:true,scope:"local_registry_and_enrolled_membership"},
};
describe("canonical machine projection in admin screens",()=>{
 it("uses physical IDs and explicit child ownership without hostname or prefix inference",()=>{
  const parsed=parseMachineOverview(fixture);
  expect(parsed.machines.map(x=>x.id)).toEqual(["h-physical-a","h-physical-b"]);
  expect(machineForTarget("legacy-child",parsed.machines)).toBe("h-physical-a");
  expect(machineForTarget("mcp:shell:renamed:invented",parsed.machines)).toBeNull();
  expect(mergeMachineMcps("h-physical-a",parsed.machines,parsed.registered,null).map(x=>x.target)).toEqual(["legacy-child"]);
  expect(parsed.machines[0]).toMatchObject({primaryTarget:"shell:renamed",catalogComplete:false,counts:{configured:null,registered:1}});
  expect(overviewFleet(fixture)?.machines.map(x=>x.id)).toEqual(["h-physical-a","h-physical-b"]);
 });
 it("uses the same identities and exact targets for connection and profile controls",()=>{
  const inventory={machines:[],targets:fixture.targets,complete:true,projection:fixture} as AccessInventory;
  const parsed=connectionInventory(inventory);
  expect(parsed.machines.map(x=>x.id)).toEqual(["h-physical-a","h-physical-b"]);
  expect(parsed.machines[0].targets).toEqual(["shell:renamed","file:renamed","legacy-child"]);
  expect(parsed.otherTargets).toEqual(["hub"]);
 });
 it("reads durable caller and machine identity without requiring retained audit events",()=>{
  const raw={schema:"gptadmin.jobs/v2",tasks:[{task_id:"old-job",target:"shell:old",tool_name:"hostname",status:"running",machine_id:"h-physical-a",started_at:1700000000,caller:{client_id:"client-retained",profile_id:"profile-retained",source:"task_admission"}}],coverage:{complete:true},counts:{active:1,queued:0,history:0}};
  expect(overviewRunning(raw,fixture,null,1700000010000)).toEqual([expect.objectContaining({id:"old-job",who:"client-retained",machineId:"h-physical-a",machineName:"same-host",durationMs:10000})]);
 });
});

it("recognizes ready and auth-required children as known pending states",()=>{
 const value=structuredClone(fixture);
 value.machines[0].catalog={complete:true,fresh:true};
 value.machines[0].children[0].status="ready";
 value.machines[0].children=[...value.machines[0].children,{...value.machines[0].children[0],ref:"login",target:"login-child",status:"auth_required"}];
 expect(overviewFleet(value)).toMatchObject({pendingMcpCount:0,pendingMcpPartial:false});
 value.machines[0].children[0].status="unknown";
 expect(overviewFleet(value)).toMatchObject({pendingMcpCount:null,pendingMcpPartial:true});
});
