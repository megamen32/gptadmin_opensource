import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import JobsScreen from "./JobsScreen";

afterEach(()=>{cleanup();window.history.replaceState(null,"","#jobs");vi.restoreAllMocks();});
const task = {job_id:"run-1",task_id:"run-1",target:"shell:old",tool_name:"hostname",status:"running",created_at:1700000000,started_at:1700000002,caller:{client_id:"client-retained",profile_id:"owner-profile",source:"task_admission"},machine_id:"physical-stable",revision:7,cancel:{supported:true,state:"not_requested",reason:""},state_source:"durable_task_ledger",observed_at:1700000010};
const page = (tasks:object[]=[task],extra:object={})=>({schema:"gptadmin.jobs/v2",tasks,total:201,complete:false,next_cursor:"cursor-next",coverage:{scope:"node_task_ledger",complete:true,unknown_machine_total:0,observed_at:1700000010,active:{total:201,complete:true},queued:{total:0,complete:true},history:{total:800,complete:true}},...extra});
const response=(body:object,status=200)=>new Response(JSON.stringify(body),{status,headers:{"Content-Type":"application/json"}});

it("shows the recorded launcher and process without relying on current clients",async()=>{
 const caller={...task.caller,connection_name:"Archived QA",connection_id:"qa-id",profile_name:"Old profile",pid:321,process_started_at_ms:1700000003000,native_session_status:"not_supplied"};
 vi.spyOn(globalThis,"fetch").mockImplementation(async input=>String(input).includes("/jobs?")?response(page([{...task,caller}])):response({taskId:"run-1",status:"completed"}));
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Открыть задачу run-1"}));
 expect(await screen.findByText(/PID 321/)).toBeInTheDocument();
 expect(screen.getAllByText(/Archived QA/).length).toBeGreaterThan(0);
 expect(screen.getByText("Archived QA · qa-id")).toBeInTheDocument();
 expect(screen.getByText(/не передана/)).toBeInTheDocument();
});

it("uses server filters and cursors, counts independently of the visible page, and loads one original receipt on demand",async()=>{
 window.history.replaceState(null,"","#jobs?machine_id=physical-stable&bucket=active");
 const requests:string[]=[];
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  const path=String(input);requests.push(path);const url=new URL(path,"http://localhost");
  if(url.pathname==="/admin/api/jobs"&&url.searchParams.get("view")==="compact"){
   if(url.searchParams.get("cursor"))return response(page([{...task,job_id:"run-2",task_id:"run-2",cancel:{supported:false,state:"not_requested"}}],{complete:true,next_cursor:undefined}));
   return response(page());
  }
  if(path==="/admin/api/tasks/run-1")return response({resultType:"complete",taskId:"run-1",status:"completed",response:{structuredContent:{result:{stdout:"ORIGINAL_RESULT_SENTINEL"}}}});
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 expect(await screen.findByText("client-retained")).toBeInTheDocument();
 expect(screen.getByText("Активные: 201")).toBeInTheDocument();
 expect(requests.some(x=>x.startsWith("/admin/api/tasks/"))).toBe(false);
 fireEvent.click(screen.getByRole("button",{name:"Показать ещё"}));
 await screen.findByRole("button",{name:"Открыть задачу run-2"});
 const queried=requests.filter(x=>x.startsWith("/admin/api/jobs")).map(x=>new URL(x,"http://localhost").searchParams);
 expect(queried.every(q=>q.get("machine_id")==="physical-stable"&&q.get("bucket")==="active"&&!q.has("offset"))).toBe(true);
 expect(queried.some(q=>q.get("cursor")==="cursor-next")).toBe(true);
 fireEvent.click(screen.getByRole("button",{name:"Открыть задачу run-1"}));
 expect(await screen.findByText(/ORIGINAL_RESULT_SENTINEL/)).toBeInTheDocument();
 expect(fetchMock.mock.calls.filter(([url])=>String(url)==="/admin/api/tasks/run-1")).toHaveLength(1);
});

it("keeps a requested cancellation distinct from executor acknowledgement",async()=>{
 let acknowledgement=false;
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input,init)=>{
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(page([{...task,...(acknowledgement?{status:"cancelled",revision:9,cancel:{supported:false,state:"acknowledged"}}:{})}],{complete:true,next_cursor:undefined,total:1}));
  if(path==="/admin/api/tasks/run-1/cancel"){
   expect(init?.method).toBe("POST");
   expect(JSON.parse(String(init?.body))).toEqual({expected_revision:7,confirm:true});
   return response({...task,status:"cancel_requested",revision:8,cancel:{supported:false,state:"requested",reason:"waiting_for_executor_acknowledgement"}},202);
  }
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Остановить задачу run-1"}));
 expect(await within(screen.getByRole("button",{name:"Открыть задачу run-1"})).findByText("Остановка запрошена")).toBeInTheDocument();
 expect(within(screen.getByRole("button",{name:"Открыть задачу run-1"})).queryByText("Остановлена")).not.toBeInTheDocument();
 acknowledgement=true;fireEvent.click(screen.getByRole("button",{name:"Обновить задачи"}));
 expect(await within(screen.getByRole("button",{name:"Открыть задачу run-1"})).findByText("Остановлена")).toBeInTheDocument();
 expect(fetchMock.mock.calls.filter(([url,init])=>String(url).endsWith("/cancel")&&init?.method==="POST")).toHaveLength(1);
});

it("does not replay a cancellation rejected because another screen changed the task revision",async()=>{
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(page([task],{complete:true,next_cursor:undefined,total:1}));
  if(path==="/admin/api/tasks/run-1/cancel")return response({detail:"task changed",reason_code:"task_revision_changed"},412);
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Остановить задачу run-1"}));
 expect(await screen.findByRole("alert")).toHaveTextContent("Обновите");
 await waitFor(()=>expect(screen.getByRole("button",{name:"Остановить задачу run-1"})).toBeDisabled());
 expect(fetchMock.mock.calls.filter(([url])=>String(url).endsWith("/cancel"))).toHaveLength(1);
});

it("reads spilled stdout only on request, in bounded parts bound to the original task",async()=>{
 const first="FIRST_PAGE\n".padEnd(32768,"x"),last="LAST_PAGE_END";
 const outputRequests:Record<string,unknown>[]=[];
 vi.spyOn(globalThis,"fetch").mockImplementation(async(input,init)=>{
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(page([{...task,status:"completed",cancel:{supported:false,state:"not_requested"}}],{complete:true,next_cursor:undefined,total:1}));
  if(path==="/admin/api/tasks/run-1")return response({resultType:"complete",taskId:"run-1",status:"completed",response:{structuredContent:{result:{_spilled:true,stdout:"preview",stdout_path:"/executor-spool/original.stdout",stdout_bytes:first.length+last.length}}}});
  if(path==="/admin/api/tasks/run-1/output"){
   const body=JSON.parse(String(init?.body));outputRequests.push(body);
   expect(body).not.toHaveProperty("path");expect(body.stream).toBe("stdout");
   const value=body.action==="download_begin"?{transfer_id:"download-1",size:first.length+last.length}:body.action==="download_chunk"?{transfer_id:"download-1",offset:body.offset,next_offset:body.offset===0?first.length:first.length+last.length,data_base64:btoa(body.offset===0?first:last),eof:body.offset!==0}:{ok:true};
   return response({status:"completed",response:{structuredContent:{result:{structuredContent:value}}}});
  }
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Открыть задачу run-1"}));
 const open=await screen.findByRole("button",{name:"Открыть полный stdout"});
 expect(outputRequests).toHaveLength(0);
 fireEvent.click(open);
 expect(await screen.findByText(/FIRST_PAGE/)).toBeInTheDocument();
 expect(outputRequests[1]).toEqual({stream:"stdout",action:"download_chunk",transfer_id:"download-1",offset:0,max_bytes:32768});
 fireEvent.click(screen.getByRole("button",{name:"Следующая часть stdout"}));
 expect(await screen.findByText("LAST_PAGE_END")).toBeInTheDocument();
 expect(outputRequests[2].offset).toBe(32768);
 expect(outputRequests.filter(r=>r.action==="download_begin")).toHaveLength(1);
});

it("keeps a failed output read explicit without replay or a broader file request",async()=>{
 const outputRequests:string[]=[];
 vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(page([{...task,status:"completed",cancel:{supported:false,state:"not_requested"}}],{complete:true,next_cursor:undefined,total:1}));
  if(path==="/admin/api/tasks/run-1")return response({resultType:"complete",taskId:"run-1",status:"completed",response:{structuredContent:{result:{_spilled:true,stdout:"preview",stdout_path:"/executor-spool/original.stdout",stdout_bytes:90000}}}});
  if(path==="/admin/api/tasks/run-1/output"){outputRequests.push(path);return response({detail:"output unavailable"},403);}
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Открыть задачу run-1"}));
 fireEvent.click(await screen.findByRole("button",{name:"Открыть полный stdout"}));
 expect(await screen.findByRole("alert")).toBeInTheDocument();
 expect(outputRequests).toEqual(["/admin/api/tasks/run-1/output"]);
});

it("refreshes the selected original receipt when a running task finishes",async()=>{
 let completed=false,reads=0;
 vi.spyOn(globalThis,"fetch").mockImplementation(async(input,init)=>{
  expect(init?.method??"GET").toBe("GET");
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(page([{...task,...(completed?{status:"completed",completed_at:1700000020,cancel:{supported:false,state:"not_requested"}}:{})}],{total:1,complete:true,next_cursor:undefined}));
  if(path==="/admin/api/tasks/run-1"){reads++;return response({resultType:"complete",taskId:"run-1",status:completed?"completed":"working",...(completed?{response:{structuredContent:{result:{stdout:"REFRESHED_ORIGINAL_RECEIPT"}}}}:{})});}
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Открыть задачу run-1"}));
 await screen.findByRole("heading",{name:"Сохранённый результат"});
 completed=true;
 fireEvent.click(screen.getByRole("button",{name:"Обновить задачи"}));
 expect(await screen.findByText("REFRESHED_ORIGINAL_RECEIPT")).toBeInTheDocument();
 expect(reads).toBe(2);
});

it("searches only loaded tools without changing the server cursor",async()=>{
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  if(String(input).startsWith("/admin/api/jobs?"))return response(page([task,{...task,job_id:"run-2",task_id:"run-2",tool_name:"system_inspect"}]));
  throw new Error("Unexpected request "+input);
 });
 render(<JobsScreen/>);
 await screen.findByRole("button",{name:"Открыть задачу run-1"});
 fireEvent.change(screen.getByRole("textbox",{name:"Поиск по загруженным задачам"}),{target:{value:"system_inspect"}});
 expect(screen.queryByRole("button",{name:"Открыть задачу run-1"})).not.toBeInTheDocument();
 expect(screen.getByRole("button",{name:"Открыть задачу run-2"})).toBeInTheDocument();
 expect(screen.getByText(/Поиск не охватывает незагруженные страницы/)).toBeInTheDocument();
 expect(fetchMock).toHaveBeenCalledTimes(1);
});

it("refreshes rows and totals after cancellation without losing the open task",async()=>{
 let cancelled=false;
 window.history.replaceState(null,"","#jobs?bucket=active");
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(cancelled?page([],{total:0,next_cursor:undefined,coverage:{scope:"node_task_ledger",complete:true,active:{total:0,complete:true},queued:{total:0,complete:true},history:{total:801,complete:true}}}):page());
  if(path==="/admin/api/tasks/run-1")return response({resultType:"complete",status:"working",taskId:"run-1"});
  if(path==="/admin/api/tasks/run-1/cancel"){cancelled=true;return response({...task,status:"cancel_requested",revision:8,cancel:{supported:false,state:"requested"}},202);}
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Открыть задачу run-1"}));
 await screen.findByRole("heading",{name:"Сохранённый результат"});
 fireEvent.click(screen.getByRole("button",{name:"Остановить задачу run-1"}));
 await screen.findByText("Активные: 0");
 expect(screen.queryByRole("button",{name:"Открыть задачу run-1"})).not.toBeInTheDocument();
 expect(screen.getByText("Остановка запрошена",{selector:"dd"})).toBeInTheDocument();
 expect(fetchMock.mock.calls.filter(([url])=>String(url).startsWith("/admin/api/jobs?")).every(([url])=>!new URL(String(url),"http://localhost").searchParams.has("cursor"))).toBe(true);
});

it("does not regress cancellation metadata when an earlier detail read finishes",async()=>{
 let finishReceipt:(r:Response)=>void=()=>{};
 vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  const path=String(input);
  if(path.startsWith("/admin/api/jobs?"))return response(page([task],{total:1,next_cursor:undefined}));
  if(path==="/admin/api/tasks/run-1")return new Promise<Response>(resolve=>{finishReceipt=resolve;});
  if(path==="/admin/api/tasks/run-1/cancel")return response({...task,status:"cancel_requested",revision:8,cancel:{supported:false,state:"requested"}},202);
  throw new Error("Unexpected request "+path);
 });
 render(<JobsScreen/>);
 fireEvent.click(await screen.findByRole("button",{name:"Открыть задачу run-1"}));
 fireEvent.click(screen.getByRole("button",{name:"Остановить задачу run-1"}));
 await waitFor(()=>expect(screen.getAllByText("Остановка запрошена").filter(e=>e.tagName!=="OPTION")).toHaveLength(2));
 finishReceipt(response({resultType:"complete",status:"working",taskId:"run-1"}));
 await screen.findByRole("heading",{name:"Сохранённый результат"});
 expect(screen.getAllByText("Остановка запрошена").filter(e=>e.tagName!=="OPTION")).toHaveLength(2);
 expect(screen.queryByRole("button",{name:"Остановить задачу run-1"})).not.toBeInTheDocument();
});

it("does not paginate a previous filter snapshot after a failed first page",async()=>{
 const fetchMock=vi.spyOn(globalThis,"fetch").mockImplementation(async(input)=>{
  const q=new URL(String(input),"http://localhost").searchParams;
  if(q.get("client_id")==="other")return response({detail:"unavailable"},503);
  return response(page());
 });
 render(<JobsScreen/>);
 await screen.findByRole("button",{name:"Показать ещё"});
 fireEvent.change(screen.getByRole("textbox",{name:"Идентификатор клиента"}),{target:{value:"other"}});
 fireEvent.click(screen.getByRole("button",{name:"Применить фильтры"}));
 await screen.findByRole("alert");
 expect(screen.getByText(/Предыдущий снимок/)).toBeInTheDocument();
 const more=screen.getByRole("button",{name:"Показать ещё"});
 expect(more).toBeDisabled();fireEvent.click(more);
 expect(fetchMock.mock.calls.filter(([url])=>new URL(String(url),"http://localhost").searchParams.has("cursor"))).toHaveLength(0);
});
