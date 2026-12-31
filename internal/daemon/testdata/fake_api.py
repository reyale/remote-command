# A scripted Messages API for the real Claude CLI. The last user text picks the reply.
import json,http.server,re,time
def blocks_for(msgs):
    c=[m for m in msgs if m['role']=='user'][-1]['content']
    run=lambda s: [{'type':'tool_use','id':'toolu_%d'%time.time_ns(),'name':'Bash','input':{'command':s,'description':'x'}}]
    if isinstance(c,list) and c[-1].get('type')=='tool_result':
        m=re.search(r'agent-msg send --re [0-9a-f-]+ [^ ]+ ',json.dumps(c))
        if m: return run(m[0]+"'pong, it'\"'\"'s here'")
        return [{'type':'text','text':'All finished.'}]
    t=c if isinstance(c,str) else ' '.join(b.get('text','') for b in c if b.get('type')=='text')
    m=re.search(r'\[agentctl\].*(agent-msg read.*)',t)
    if m: return run(m[1].strip())
    t=t.lower()
    if 'please run' in t: return [{'type':'tool_use','id':'toolu_%d'%time.time_ns(),'name':'Bash','input':{'command':'touch /tmp/x; sleep 6; echo ran > made.txt','description':'x'}}]
    if 'please ask' in t: return [{'type':'tool_use','id':'toolu_%d'%time.time_ns(),'name':'AskUserQuestion','input':{'questions':[{'question':'Which?','header':'Pick','multiSelect':False,'options':[{'label':'A','description':'a'},{'label':'B','description':'b'}]}]}}]
    if 'please wait' in t: time.sleep(8)
    return [{'type':'text','text':'Hello.'}]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(s,*a): pass
    def do_GET(s): s.send_response(404); s.end_headers()
    do_HEAD=do_GET
    def do_POST(s):
        q=json.loads(s.rfile.read(int(s.headers.get('content-length',0))) or b'{}')
        if 'messages' not in q.keys() or 'count_tokens' in s.path:
            b=b'{"input_tokens":10}'; s.send_response(200); s.send_header('content-type','application/json'); s.send_header('content-length',str(len(b))); s.end_headers(); s.wfile.write(b); return
        bl=blocks_for(q['messages']) if q.get('tools') else [{'type':'text','text':'title'}]
        stop='tool_use' if bl[0]['type']=='tool_use' else 'end_turn'
        m={'id':'msg_%d'%time.time_ns(),'type':'message','role':'assistant','model':q.get('model','x'),'content':[],'stop_reason':None,'stop_sequence':None,'usage':{'input_tokens':10,'output_tokens':1}}
        try:
            if not q.get('stream'):
                m.update(content=bl,stop_reason=stop); b=json.dumps(m).encode(); s.send_response(200); s.send_header('content-type','application/json'); s.send_header('content-length',str(len(b))); s.end_headers(); s.wfile.write(b); return
            s.send_response(200); s.send_header('content-type','text/event-stream'); s.end_headers()
            def ev(t,**k): s.wfile.write(f'event: {t}\ndata: {json.dumps(dict(type=t,**k))}\n\n'.encode()); s.wfile.flush()
            ev('message_start',message=m)
            for i,b in enumerate(bl):
                if b['type']=='text':
                    ev('content_block_start',index=i,content_block={'type':'text','text':''}); ev('content_block_delta',index=i,delta={'type':'text_delta','text':b['text']})
                else:
                    ev('content_block_start',index=i,content_block=dict(b,input={})); ev('content_block_delta',index=i,delta={'type':'input_json_delta','partial_json':json.dumps(b['input'])})
                ev('content_block_stop',index=i)
            ev('message_delta',delta={'stop_reason':stop,'stop_sequence':None},usage={'output_tokens':5}); ev('message_stop')
        except BrokenPipeError: pass
http.server.ThreadingHTTPServer(('127.0.0.1',9000),H).serve_forever()
