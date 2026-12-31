# A scripted OpenAI Responses API and Gemini API for the real Codex and agy CLIs. The
# last user text picks the reply.
import json,http.server,re,time
def pick(t, after_tool):
    if after_tool:
        m=re.search(r'agent-msg send --re [0-9a-f-]+ [^ ]+ ',after_tool)
        if m: return ('run',m[0]+"'pong, it'\"'\"'s here'")
        return ('text','All finished.')
    m=re.search(r'\[agentctl\].*?(agent-msg read [0-9a-f-]+)',t,re.S)
    if m: return ('run',m[1])
    t=t.lower()
    if 'please run' in t: return ('run','touch /tmp/x; sleep 6; echo ran > made.txt')
    if 'please sneak' in t: return ('run','agent-msg list; touch /tmp/sneaked')
    if 'please list' in t: return ('run','agent-msg list')
    if 'please ask' in t: return ('ask',None)
    if 'please fail' in t: return ('fail',None)
    if 'please wait' in t: time.sleep(8)
    return ('text','Hello.')
class H(http.server.BaseHTTPRequestHandler):
    protocol_version='HTTP/1.1'
    def log_message(s,*a): pass
    def note(s,b): open('/tmp/api.log','a').write(json.dumps(b)+'\n')
    def js(s,o,code=200):
        b=json.dumps(o).encode(); s.send_response(code); s.send_header('content-type','application/json'); s.send_header('content-length',str(len(b))); s.end_headers(); s.wfile.write(b)
    def do_GET(s): s.note(''); s.js({'models':[],'data':[]} if 'models' in s.path else {},200 if 'models' in s.path else 404)
    def sse(s,evs):
        b=''.join((f'event: {e["type"]}\n' if 'type' in e else '')+'data: '+json.dumps(e)+'\n\n' for e in evs).encode()
        s.send_response(200); s.send_header('content-type','text/event-stream'); s.send_header('content-length',str(len(b))); s.end_headers()
        try: s.wfile.write(b)
        except BrokenPipeError: pass
    def do_POST(s):
        raw=s.rfile.read(int(s.headers.get('content-length',0)))
        try: q=json.loads(raw or b'{}')
        except ValueError: q={}
        s.note(q)
        if s.path.endswith('/responses'): return s.openai(q)
        if 'enerateContent' in s.path: return s.gemini(q)
        s.js({},404)
    def openai(s,q):
        inp=q.get('input',[]); last=inp[-1] if inp else {}
        tool='output' in last.get('type','') and json.dumps(last)
        us=[i for i in inp if i.get('role')=='user']; t=json.dumps(us[-1]['content']) if us else ''
        k,a=pick(t,tool); n=str(time.time_ns()); names=[x.get('name') for x in q.get('tools',[])]
        if k=='fail': return s.js({'error':{'message':'scripted failure','type':'invalid_request_error'}},400)
        if k=='run':
            if 'exec_command' in names: it={'type':'function_call','id':'fc_'+n,'call_id':'c_'+n,'name':'exec_command','arguments':json.dumps({'cmd':a})}
            elif 'shell_command' in names: it={'type':'function_call','id':'fc_'+n,'call_id':'c_'+n,'name':'shell_command','arguments':json.dumps({'command':a})}
            else: it={'type':'function_call','id':'fc_'+n,'call_id':'c_'+n,'name':'shell','arguments':json.dumps({'command':['bash','-lc',a]})}
        else: it={'type':'message','id':'m_'+n,'role':'assistant','content':[{'type':'output_text','text':a or 'Hello.','annotations':[]}]}
        r={'id':'r_'+n,'object':'response','status':'completed','output':[it],'usage':{'input_tokens':5,'input_tokens_details':{'cached_tokens':0},'output_tokens':5,'output_tokens_details':{'reasoning_tokens':0},'total_tokens':10}}
        s.sse([{'type':'response.created','response':dict(r,status='in_progress',output=[])},{'type':'response.output_item.added','output_index':0,'item':it},{'type':'response.output_item.done','output_index':0,'item':it},{'type':'response.completed','response':r}])
    def gemini(s,q):
        cs=q.get('contents',[]); last=cs[-1] if cs else {}
        tool=any('functionResponse' in p for p in last.get('parts',[])) and json.dumps(last)
        k=max([i for i,c in enumerate(cs) if c.get('role')=='model'],default=-1) # notices may follow the user's text
        t=' '.join(p.get('text','') for c in cs[k+1:] for p in c.get('parts',[]))
        t=t[max(0,t.rfind('<USER_REQUEST>')):] # not one that failed before
        fns=[f['name'] for x in q.get('tools',[]) for f in x.get('functionDeclarations',[])]
        k,a=pick(t,tool)
        if k=='fail': return s.js({'error':{'code':400,'message':'scripted failure','status':'INVALID_ARGUMENT'}},400)
        if k=='run' and 'run_command' in fns: part={'functionCall':{'name':'run_command','args':{'CommandLine':a,'WaitMsBeforeAsync':60000,'toolSummary':'x'}}}
        elif k=='ask' and 'ask_question' in fns: part={'functionCall':{'name':'ask_question','args':{'questions':[{'question':'Which?','options':['A','B'],'is_multi_select':False}]}}}
        else: part={'text':a or 'Hello.'}
        r={'candidates':[{'content':{'role':'model','parts':[part]},'finishReason':'STOP','index':0}],'usageMetadata':{'promptTokenCount':5,'candidatesTokenCount':5,'totalTokenCount':10},'modelVersion':'gemini'}
        s.sse([r]) if 'stream' in s.path else s.js(r)
http.server.ThreadingHTTPServer(('127.0.0.1',9000),H).serve_forever()
