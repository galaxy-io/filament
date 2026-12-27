"""Wrap house HTML blocks so people see the block and agents read Markdown.
Usage: agentify.py <file.mdx>...   (rewrites in place, idempotent)"""
import re,sys
from html.parser import HTMLParser
class N:
    def __init__(s,tag,attrs,parent): s.tag=tag; s.attrs=dict(attrs); s.kids=[]; s.parent=parent
    def cls(s): return (s.attrs.get('classname') or s.attrs.get('class') or '').split()
class P(HTMLParser):
    def __init__(s): super().__init__(convert_charrefs=True); s.root=N('root',[],None); s.cur=s.root
    def handle_starttag(s,t,a):
        n=N(t,a,s.cur); s.cur.kids.append(n)
        if t not in('br','img','i') : s.cur=n
    def handle_startendtag(s,t,a): s.cur.kids.append(N(t,a,s.cur))
    def handle_endtag(s,t):
        c=s.cur
        while c is not s.root and c.tag!=t: c=c.parent
        if c is not s.root: s.cur=c.parent
    def handle_data(s,d): s.cur.kids.append(d)
def md(n):
    if isinstance(n,str): return re.sub(r'\s+',' ',n)
    inner=''.join(md(k) for k in n.kids)
    t=n.tag
    if t=='code': return '`'+inner.strip()+'`'
    if t in('strong','b'): return '**'+inner.strip()+'**'
    if t in('em',): return '*'+inner.strip()+'*'
    if t=='a' and n.attrs.get('href'): return '['+inner.strip()+']('+n.attrs['href']+')'
    if t=='br': return ' '
    return inner
def text(n): return re.sub(r'\s+',' ',md(n)).strip()
def find(n,c,out=None):
    out=[] if out is None else out
    for k in n.kids:
        if isinstance(k,str): continue
        if c in k.cls(): out.append(k)
        else: find(k,c,out)
    return out
def els(n): return [k for k in n.kids if not isinstance(k,str)]
def flow(b):
    out=[]; lab=b.attrs.get('aria-label')
    if lab: out.append(lab.strip().rstrip('.')+'.'); out.append('')
    def node(x):
        t=find(x,'gx-node-title'); s=find(x,'gx-node-sub')
        t=text(t[0]) if t else text(x); s=text(s[0]) if s else ''
        return t+(' ('+s+')' if s else '')
    groups=find(b,'gx-flow-group')
    if groups:
        for i,g in enumerate(groups,1):
            l=find(g,'gx-flow-label'); nodes=[node(x) for x in find(g,'gx-node')]
            out.append('%d. %s'%(i,(text(l[0])+': ' if l else '')+', '.join(nodes)))
    else:
        for i,x in enumerate(find(b,'gx-node'),1): out.append('%d. %s'%(i,node(x)))
    return out
def points(b):
    out=[]
    for item in els(b):
        l=find(item,'gx-point-label')
        if not l: 
            t=text(item)
            if t: out.append('- '+t)
            continue
        lab=text(l[0]); rest=' '.join(text(k) if not isinstance(k,str) else k.strip() for k in item.kids if k is not l[0]).strip()
        rest=re.sub(r'\s+',' ',rest)
        out.append('- **%s**%s'%(lab,(' — ' if False else ': ')+rest if rest else ''))
    return out
def facts(b):
    rows=[]
    for item in els(b):
        k=els(item)
        if len(k)>=2: rows.append((text(k[0]),' '.join(text(x) for x in k[1:])))
        elif k: rows.append((text(k[0]),''))
    if not rows: return []
    return ['| | |','| --- | --- |']+['| %s | %s |'%(a.replace('|','\\|'),b.replace('|','\\|')) for a,b in rows]
def menu(b): return [' > '.join(text(s) for s in els(b) if s.tag=='span')]
KINDS={'gx-flow':flow,'gx-points':points,'gx-facts':facts,'gx-menu-path':menu}
OPEN=re.compile(r'^(\s*)<div className="(gx-flow|gx-points|gx-facts|gx-menu-path)(?: [^"]*)?"[^>]*>')
def process(src):
    L=src.split('\n'); out=[]; i=0; n=0; code=False
    while i<len(L):
        l=L[i]
        if l.strip().startswith('```'): code=not code
        m=None if code else OPEN.match(l)
        prev=next((x for x in reversed(out) if x.strip()),'')
        if not m or 'Visibility for="humans"' in prev: out.append(l); i+=1; continue
        ind=m.group(1); depth=0; j=i
        while True:
            s=L[j]; depth+=len(re.findall(r'<div\b(?![^>]*/>)',s))-s.count('</div>')
            if depth<=0: break
            j+=1
        block=L[i:j+1]; p=P(); p.feed('\n'.join(block)); b=els(p.root)[0]
        lines=KINDS[m.group(2)](b)
        if not lines: out+=block; i=j+1; continue
        out+=[ind+'<Visibility for="humans">']+block+[ind+'</Visibility>','',ind+'<Visibility for="agents">']+[(ind+'  '+x) if x else '' for x in lines]+[ind+'</Visibility>']
        n+=1; i=j+1
    return '\n'.join(out),n
if __name__=='__main__':
    tot=0
    for f in sys.argv[1:]:
        s=open(f).read(); t,n=process(s)
        if n: open(f,'w').write(t); tot+=n
    print('wrapped',tot,'blocks')
