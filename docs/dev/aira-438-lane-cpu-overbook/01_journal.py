# streams the daemon journal once; keeps scope ids hashed, no command text
import subprocess,re,csv,hashlib,collections,os
D=os.path.join(os.path.expanduser(os.environ.get('AIRA_438_DATA','~/tmp/aira-438-measure')),''); os.makedirs(D,exist_ok=True)
p=subprocess.Popen(['journalctl','--user','-u','aira-daemon','--no-pager','-o','short-unix'],stdout=subprocess.PIPE,text=True,errors='replace')
h=lambda s:hashlib.sha1(s.encode()).hexdigest()[:16]
s=csv.writer(open(D+'samples.csv','w')); g=csv.writer(open(D+'lanegrants.csv','w')); r=csv.writer(open(D+'cpuresize.csv','w'))
s.writerow('t scope worker service age weight use wait'.split()); g.writerow('t seq reserve booking waited lane cap jobs'.split()); r.writerow('t kind scope old new rate'.split())
RS=re.compile(r'sample scope=(\S+) worker=(\S+) service=(\S+) age=(\d+)s actual=(\S+) use=(\S+) wait=(\S+)')
RG=re.compile(r'small-lane grant seq=(\d+) reserve=(\d+) booking=(\d+) waited=(\d+) lane=(\d+)/(\d+) jobs=(\d+)')
RR=re.compile(r'auto-resize: cpu-(downgrade|rebound) scope=(\S+) old_cpu=(\d+) new_cpu=(\d+) cpu_rate=(\S+)')
n=collections.Counter(); st=[]
for l in p.stdout:
    t=l.split(' ',1)[0]
    m=RS.search(l)
    if m: s.writerow([t,h(m[1]),*m.groups()[1:]]); n['s']+=1; continue
    m=RG.search(l)
    if m: g.writerow([t,*m.groups()]); n['g']+=1; continue
    m=RR.search(l)
    if m: r.writerow([t,m[1],h(m[2]),m[3],m[4],m[5]]); n['r']+=1; continue
    if 'small-job lane' in l or 'cpu slots' in l.lower(): st.append(l.split('aira daemon:')[-1].strip()[:120]+' @'+t)
print(n); print(*st[-15:],sep='\n')
