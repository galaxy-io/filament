import re,sys
bad=0
for p in sys.argv[1:]:
    t=open(p).read(); t=re.sub(r'<Visibility for="agents">.*?</Visibility>','',t,flags=re.S); body=re.sub(r'```.*?```','',t,flags=re.S); fm=re.sub(r'^---.*?---','',body,flags=re.S)
    prose=re.sub(r'<[^>]+>','',re.sub(r'`[^`]*`','',fm)); prose='\n'.join(l for l in prose.split('\n') if not l.strip().startswith('|'))
    prose=re.sub(r'\]\([^)]*\)','',prose)
    issues=[]
    if re.search(r'^#{2,3} \d+\.',body,flags=re.M): issues.append('numbered heading')
    n=len([m for m in re.findall(r'^\s*```([a-z]+)\s*$',t,flags=re.M) if m!='mermaid']); 
    if n: issues.append(f'{n} untitled code blocks')
    if re.search(r'^\s*[-*] \*\*[^*]+\*\*[.:]',body,flags=re.M): issues.append('bold-lead bullets')
    if re.search(r'^## (FAQ|Troubleshooting)',body,flags=re.M): issues.append('FAQ/troubleshooting section')
    if re.search(r'<Card [^>]*icon=',body): issues.append('card icons')
    w=sum(1 for m in re.finditer(r'<Tab title="Web app"[^>]*>(.*?)</Tab>',body,flags=re.S) if 'shot-slot' not in m.group(1) and 'className="shot"' not in m.group(1) and 'no-shot' not in m.group(1))
    if w: issues.append(f'{w} Web app tabs without a screenshot or placeholder')
    k=len(re.findall(r';\s',prose))+len(re.findall(r'—',prose)); 
    if k: issues.append(f'{k} semicolons/dashes')
    c=len(re.findall(r'[a-z]:\s*$|[a-z]: [A-Za-z]',prose,flags=re.M))
    if c: issues.append(f'{c} colons in prose')
    paras=[x for x in re.split(r'\n\s*\n',prose) if x.strip() and not x.strip().startswith(('#','-','*','1.'))]
    lp=sum(1 for x in paras if len(x.split())>60)
    if lp: issues.append(f'{lp} long paragraphs')
    st=len(re.findall(r'<Step ',t))
    if st>6: issues.append(f'{st} steps')
    print(('OK  ' if not issues else 'FIX ')+p+('' if not issues else ' — '+', '.join(issues))); bad+=bool(issues)
print(bad,'pages need work')
