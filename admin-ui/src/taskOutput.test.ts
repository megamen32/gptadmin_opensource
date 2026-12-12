import { expect, it } from "vitest";
import { decodeOutputPage, outputPageContext, decodeOutputChunk, outputPendingTask, parseOutputSnapshot, taskOutputStreams } from "./taskOutput";
it("accepts output paths only from the structured spilled receipt", () => {
 expect(taskOutputStreams({arguments:{_spilled:true,stdout_path:"/not-a-result"},result:{_spilled:true,stdout_path:"/spool/out",stderr_path:"C:\\spool\\err"}})).toEqual(["stdout","stderr"]);
 expect(taskOutputStreams({result:{_spilled:true,stdout_path:"relative",stderr_path:"/bad\npath"}})).toEqual([]);
});
it("binds parts to snapshot, offset, exact bytes and end of file", () => {
 const snapshot=parseOutputSnapshot({result:{transfer:{transfer_id:"t",size:3}}});
 const value={transfer_id:"t",offset:0,next_offset:3,eof:true,data_base64:"YWJj"};
 expect(new TextDecoder().decode(decodeOutputChunk(value,snapshot,0,32768).bytes)).toBe("abc");
 for(const bad of [{...value,transfer_id:"other"},{...value,offset:1},{...value,next_offset:4},{...value,eof:false},{...value,data_base64:"YWJj===="}])expect(()=>decodeOutputChunk(bad,snapshot,0,32768)).toThrow();
 expect(()=>decodeOutputChunk(value,snapshot,0,2)).toThrow();
});
it("preserves the original pending read identity and rejects failed transfers", () => {
 expect(outputPendingTask({status:"running",job_id:"ot1.original-read"})).toBe("ot1.original-read");
 expect(outputPendingTask({status:"completed",job_id:"ot1.original-read"})).toBeNull();
 expect(()=>parseOutputSnapshot({status:"failed",result:{transfer_id:"t",size:3}})).toThrow();
});

it("assigns complete UTF-8 characters to the page containing their first byte in either direction",()=>{
 const data=new TextEncoder().encode("a".repeat(32767)+"Я"+"b".repeat(2097152));
 const page=(offset:number)=>{
  const bytes=data.slice(offset,offset+32768);
  const context=outputPageContext(bytes,offset,data.length);
  return decodeOutputPage(bytes,data.slice(offset-context.before,offset),data.slice(offset+bytes.length,offset+bytes.length+context.after));
 };
 expect(page(0)).toBe("a".repeat(32767)+"Я");
 expect(page(32768)).toBe("b".repeat(32767));
 expect(page(0)).toBe("a".repeat(32767)+"Я");
 expect(page(32768)).not.toContain("�");
});
