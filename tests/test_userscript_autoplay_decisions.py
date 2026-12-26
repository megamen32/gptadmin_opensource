"""Pure decisions from the exact single-file userscript, without DOM, clocks or transport."""
from pathlib import Path
import subprocess

SCRIPT = Path(__file__).resolve().parents[1] / "public/mcp-bridge.user.js"


def test_deepseek_autoplay_pure_observation_and_transition_tables():
    text = SCRIPT.read_text()
    start = text.index("// BEGIN pure DeepSeek decisions")
    end = text.index("// END pure DeepSeek decisions.", start)
    core = text[start:end]
    assertions = r'''
const assert = require('node:assert/strict');
const observed=(rawKey, overrides={})=>({rawKey:String(rawKey),owned:true,messageCount:1,contentCount:0,messageOwned:true,containsContent:false,userMarker:true,footerCount:0,...overrides});
const user=observed(3), assistant=observed(4,{contentCount:1,containsContent:true,userMarker:false,footerCount:1});
const layout=(items,extras={})=>({listCount:2,populatedCount:1,messageCount:items.length,items,...extras});
assert.deepEqual(classifyDeepSeekRows(layout([user,assistant])),[{key:3,role:'user',completed:false},{key:4,role:'assistant',completed:true}]);
assert.deepEqual(classifyDeepSeekRows(layout([observed(-3,{userMarker:false}),assistant])).map(r=>r.role),['user','assistant']);
assert.deepEqual(classifyDeepSeekRows(layout([],{populatedCount:0})),[]);
for(const input of [layout([user,assistant],{populatedCount:2}),layout([user,assistant],{messageCount:3}),layout([user,{...assistant,rawKey:'3'}]),layout([{...user,userMarker:false},assistant]),layout([user,{...assistant,userMarker:true}]),layout([user,{...assistant,containsContent:false}]),layout([user,{...assistant,owned:false}]),layout([{...user,footerCount:1},assistant]),layout([user,{...assistant,footerCount:2}])])assert.equal(classifyDeepSeekRows(input),null);
const command='{"target":"hub","tool":"ro","args":{"code":"return 7"}}';
const fence={oneDirectBlock:true,onlyBlock:true,quoted:false,language:'mcp',raw:command};
const candidate=parseAutoCommand(fence);
assert.equal(candidate.raw,command);
for(const change of [{quoted:true},{onlyBlock:false},{oneDirectBlock:false},{language:'json'},{raw:'{"target":"hub","tool":"ro","args":[],"extra":1}'}])assert.equal(parseAutoCommand({...fence,...change}),null);
for(const key of [5,-5]) assert(confirmedDeepSeekSend(new Set([3,4]),[{key,role:'user',text:'result'}],'result',true));
for(const [rows,cleared] of [[[{key:2,role:'user',text:'result'}],true],[[{key:3,role:'user',text:'result'}],true],[[{key:5,role:'assistant',text:'result'}],true],[[{key:5,role:'user',text:'changed'}],true],[[{key:5,role:'user',text:'result'}],false]])assert(!confirmedDeepSeekSend(new Set([3,4]),rows,'result',cleared));
const rows=[{key:5,role:'user',text:'question'},{key:6,role:'assistant',text:command,completed:true}];
const intent={before:new Set([3,4]),high:4,expected:'question',opened:0,observed:{key:6,user:5},confirmation:{raw:command,at:100}};
const facts={rows,now:800,candidate,claimed:false,busy:false,editorReady:true,mode:'hub-ro',count:0,claimedCount:0,runLimit:20};
const decide=(change={},intentChange={})=>decideAutoExecution({...intent,...intentChange},{...facts,...change});
assert.equal(decide().kind,'execute');
for(const [change,intentChange,kind] of [[{now:300001},{},'clear'],[{rows:[rows[0],{...rows[1],completed:false}]},{},'observe'],[{}, {observed:null},'wait'],[{}, {confirmation:null},'confirm'],[{now:749},{},'wait'],[{busy:true},{},'wait'],[{candidate:null},{},'clear'],[{claimed:true},{},'clear'],[{editorReady:false},{},'pause'],[{candidate:{cmd:{target:'hub',tool:'exec'},raw:command}},{},'pause'],[{count:20},{},'pause'],[{rows:[{...rows[0],role:'assistant'},rows[1]]},{},'wait']])assert.equal(decide(change,intentChange).kind,kind);
assert.deepEqual(observedAutoTail(6,{assistantKey:6},rows),{high:6,invalid:false});
assert.deepEqual(observedAutoTail(6,{assistantKey:6},[...rows,{key:7,role:'user'},{key:8,role:'assistant'}]),{high:8,invalid:true});
assert.deepEqual(observedAutoTail(8,{assistantKey:6},rows),{high:8,invalid:true});
assert.deepEqual(observedAutoTail(6,{assistantKey:6},null),{high:6,invalid:true});
for(const value of [null,{},[],{isError:'true',structuredContent:{status:'completed'}},{content:[{}]},{content:[],structuredContent:{}},{resultType:'task',content:[{type:'text',text:'pending'}]}])assert(!validMcpToolReceipt(value));
for(const value of [{structuredContent:{status:'completed',result:'ok'}},{content:[{type:'text',text:'ok'}]},{content:[],structuredContent:{result:'ok'}}])assert(validMcpToolReceipt(value));
for(const value of [{},{status:'completed',server_id:'fixture',response:{}},{status:'running',server_id:'fixture',response:{result:'ok'}},{status:'completed',server_id:'fixture',response:{content:[{}]}},{status:'completed',server_id:'fixture',response:{structuredContent:{status:'running',job_id:'fixture'}}},{status:'completed',server_id:'fixture',response:{isError:true,content:[{type:'text',text:'failure'}]}}])assert(!validRelayReceipt(value));
assert(validRelayReceipt({status:'completed',server_id:'fixture',response:{content:[{type:'text',text:'ok'}]}}));
assert(validRelayReceipt({status:'completed',server_id:'control:fixture',response:{tools:[]}}));
const consent={requested:true,existing:null,affirmed:false,selected:'hub-ro',shown:'hub-ro',contextMatches:true,scopeSelected:false};
assert.equal(trustedAutoMode(consent),null);
assert.equal(trustedAutoMode({...consent,affirmed:true}),'hub-ro');
assert.equal(trustedAutoMode({...consent,affirmed:true,shown:'granted-tools'}),null);
assert.equal(trustedAutoMode({...consent,existing:'hub-ro',shown:'granted-tools'}),'hub-ro');
assert.equal(trustedAutoMode({...consent,affirmed:true,selected:'granted-tools',shown:'granted-tools'}),'granted-tools');
assert.equal(trustedAutoMode({...consent,affirmed:true,contextMatches:false}),null);
const downgrade={...consent,existing:'granted-tools',scopeSelected:true};
for(const [input,expected] of [[downgrade,'hub-ro'],[{...downgrade,scopeSelected:false},'granted-tools'],[{...downgrade,shown:'granted-tools'},'granted-tools'],[{...downgrade,contextMatches:false},null],[{...downgrade,requested:false},null],[{...consent,scopeSelected:true},null],[{...consent,existing:'hub-ro',scopeSelected:true,selected:'granted-tools',shown:'granted-tools'},'hub-ro']]) assert.equal(trustedAutoMode(input),expected);
const origin={...decide().origin,generation:1};
assert(autoOriginMatches(origin,1,rows,command));
for(const [generation,actual,raw] of [[2,rows,command],[1,[...rows,{key:7,role:'user',text:'new'},{key:8,role:'assistant',completed:true}],command],[1,[{...rows[0],text:'changed'},rows[1]],command],[1,rows,'other'],[1,[rows[0],{...rows[1],completed:false}],command]])assert(!autoOriginMatches(origin,generation,actual,raw));
'''
    result = subprocess.run(["node", "-e", core + "\n" + assertions], capture_output=True, text=True, check=False)
    assert result.returncode == 0, result.stderr
