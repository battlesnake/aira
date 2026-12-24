// Independent tick simulator (written from the wording of the two rules, not from simlib.py).
// jobs.tsv: enq start wall peak cap book cpu cores pred owner wait end ; ceil.tsv: t eff conf sliceAnon memAvail (GiB)
// Truth memory profile per job, all calibrated to the same time-average ratio live/peak = 0.66:
//   prof 0: flat 0.66*peak from the start (what simlib assumes; admission effectively sees the final peak)
//   prof 1: linear climb to the FULL peak at 0.68 of the run, flat after (mean 0.66)
//   prof 2: flat 0.6*peak, then the full peak for the last 15% of the run (mean 0.66)
// ext=1: adds w(t)=max(0, recorded real slice anon - model on the recorded schedule): slice memory with no run row (aitest workers).
// cont>0: jobs slow down when the running jobs' recorded cores sum exceeds cont.
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <vector>
#include <deque>
#include <algorithm>
#include <cmath>
using namespace std; typedef double D; const D G=1073741824.0;
struct J{D arr,start,wall,peak,cap,book,cpu,cores,pred;int own;D wait,end; int trig;D think; vector<int> dep;};
vector<J> js; vector<D> ct,cout_,creal; const D MT=84338860032.0/G;
int prof; D live(const J&j,D frac){ if(prof==0)return .66*j.peak; if(prof==1)return j.peak*min(1.0,frac/.68); return frac<.85?.6*j.peak:j.peak;}
int main(int c,char**v){ // rule M L prof ext cont closed [k]
  const char*rule=v[1]; D M=atof(v[2]),L=atof(v[3]); prof=atoi(v[4]); int ext=atoi(v[5]); D cont=atof(v[6]); int closed=atoi(v[7]); D band=c>8?atof(v[8]):8; D flo=c>9?atof(v[9]):8;
  FILE*f=fopen("jobs.tsv","r"); J j; D pk,cp,bk,pr; long a,b,w,e,wt;int o,cu;
  while(fscanf(f,"%ld %ld %ld %lf %lf %lf %d %lf %lf %d %ld %ld",&a,&b,&w,&pk,&cp,&bk,&cu,&j.cores,&pr,&o,&wt,&e)==12){j.arr=a/1e3;j.start=b/1e3;j.wall=max(w/1e3,.001);j.peak=pk/G;j.cap=cp/G;j.book=bk/G;j.cpu=cu;j.pred=pr/G;j.own=o;j.wait=wt/1e3;j.end=e/1e3;j.trig=-1;j.think=0;js.push_back(j);} fclose(f);
  f=fopen("ceil.tsv","r"); D t0,ef,cf,sa,ma; while(fscanf(f,"%lf %lf %lf %lf %lf",&t0,&ef,&cf,&sa,&ma)==5){ct.push_back(t0/1e3);cout_.push_back(MT-ma-sa);creal.push_back(sa);} fclose(f);
  D T0=ct.front(),T1=ct.back();
  // closed-loop triggers: same owner, latest recorded end <= this enqueue, within 30 min
  if(closed){ vector<int> ord(js.size()); for(size_t i=0;i<ord.size();i++)ord[i]=i; sort(ord.begin(),ord.end(),[](int x,int y){return js[x].end<js[y].end;});
    vector<int> last(100000,-1); size_t p=0; for(size_t i=0;i<js.size();i++){ while(p<ord.size()&&js[ord[p]].end<=js[i].arr){last[js[ord[p]].own]=ord[p];p++;} int k=last[js[i].own]; if(k>=0&&js[i].arr-js[k].end<=1800){js[i].trig=k;js[i].think=js[i].arr-js[k].end;js[k].dep.push_back(i);} } }
  const D dt=0.5;
  // w(t) on the recorded schedule
  vector<D> extw(ct.size(),0); { vector<pair<D,int>> ev; for(size_t s=0;s<ct.size();s++){} 
    vector<D> msum(ct.size(),0); for(auto&x:js){ size_t i=lower_bound(ct.begin(),ct.end(),x.start)-ct.begin(); for(;i<ct.size()&&ct[i]<x.end;i++) msum[i]+=live(x,(ct[i]-x.start)/x.wall);} 
    vector<D> rat; for(size_t i=0;i<ct.size();i++){ extw[i]=max(0.0,creal[i]-msum[i]); }
    if(!strcmp(rule,"calib")){ vector<D> m2=msum,r=creal,ex=extw; sort(m2.begin(),m2.end());sort(r.begin(),r.end());sort(ex.begin(),ex.end()); size_t n=m2.size(); auto q=[&](vector<D>&z,D p){return z[(size_t)(p*(n-1))];}; D s1=0,s2=0;for(size_t i=0;i<n;i++){s1+=msum[i];s2+=creal[i];}
      printf("prof%d recorded schedule: model mean %.1f p50 %.1f p90 %.1f p99 %.1f p99.9 %.1f max %.1f | real mean %.1f p50 %.1f p90 %.1f p99 %.1f p99.9 %.1f max %.1f | unexplained p50 %.1f p99 %.1f max %.1f\n",prof,s1/n,q(m2,.5),q(m2,.9),q(m2,.99),q(m2,.999),m2[n-1],s2/n,q(r,.5),q(r,.9),q(r,.99),q(r,.999),r[n-1],q(ex,.5),q(ex,.99),ex[n-1]); return 0;} }
  struct R{int id;D done,gt,hw;}; vector<R> run; deque<pair<int,D>> q; vector<pair<D,int>> fut; // future closed-loop arrivals
  auto cmp=[](const pair<D,int>&x,const pair<D,int>&y){return x.first>y.first;};
  vector<int> exo; vector<char> in(js.size(),0); for(size_t i=0;i<js.size();i++) if(js[i].arr>=T0&&js[i].arr<=T1) in[i]=1;
  for(size_t i=0;i<js.size();i++) if(!in[i]&&js[i].start<T0&&js[i].end>T0){in[i]=2; run.push_back({(int)i,T0-js[i].start,js[i].start,0});}
  for(size_t i=0;i<js.size();i++) if(in[i]==1&&!(closed&&js[i].trig>=0&&in[js[i].trig])) exo.push_back(i);
  size_t xi=0,ci=0; D wait=0,wmax=0,over=0,av8=0,av4=0,av0=0,mn=1e9,pkmax=0,stretch=0,svc=0,o46=0; long n=0,maxq=0; vector<D> ws; bool today=!strcmp(rule,"today"); bool cpug=!strcmp(rule,"todaycpu")||!strcmp(rule,"todaycpunodown"); bool nodown=!strcmp(rule,"todaycpunodown"); if(cpug)today=true; bool div=false; D t=T0;
  auto charge=[&](const R&r,D t){const J&x=js[r.id]; if(t-r.gt<180) return x.book; D nw=max(.25,ceil(1.35*r.hw*16)/16); return (nw<x.book&&x.book-nw>=.25&&nw<=.85*x.book)?nw:x.book;};
  for(;;t+=dt){ while(ci+1<ct.size()&&ct[ci+1]<=t)ci++; 
    D cs=0; for(auto&r:run)cs+=js[r.id].cores; D sp=(cont>0&&cs>cont)?cont/cs:1;
    // advance + finish
    for(size_t i=0;i<run.size();){ R&r=run[i]; J&x=js[r.id]; r.done+=dt*sp; if(r.done>=x.wall){ for(int d:x.dep) if(in[d]==1){ fut.push_back({max(js[d].arr,t+js[d].think),d}); push_heap(fut.begin(),fut.end(),cmp);} stretch+=max(0.0,(t-r.gt)-x.wall); run[i]=run.back();run.pop_back();} else i++; }
    while(xi<exo.size()&&js[exo[xi]].arr<=t) {q.push_back({exo[xi],js[exo[xi]].arr});xi++;} 
    while(!fut.empty()&&fut.front().first<=t){pop_heap(fut.begin(),fut.end(),cmp); q.push_back({fut.back().second,fut.back().first}); fut.pop_back();}
    D W=ext?extw[ci]:0, S=W,rec=0,bookd=0,ramp=0,cpu=0; int N=run.size();
    for(auto&r:run){J&x=js[r.id]; D m=live(x,r.done/x.wall); r.hw=max(r.hw,m); S+=m; if(today){bookd+=charge(r,t); if(t-r.gt<20)ramp+=max(0.0,x.book-m); if(nodown||!(x.cores<.05&&t-r.gt>180))cpu+=x.cpu;} else if(!strcmp(rule,"grow"))rec+=max(0.0,x.pred-m); else if(!strcmp(rule,"growhalf"))rec+=t-r.gt<60?x.pred:.5*max(0.0,x.pred-m); else if(t-r.gt<60)rec+=x.pred;}
    if(t<=T1){ svc+=dt; D mv=M-cout_[ci]-S; if(S>L)over+=dt; if(S>46)o46+=dt; if(mv<8)av8+=dt; if(mv<4)av4+=dt; if(mv<0)av0+=dt; mn=min(mn,mv); pkmax=max(pkmax,S);} 
    D room=M-cout_[ci]; D lim=min(L,min(M-16,room-8));
    auto fits=[&](const J&x){ if(today){ D used=max(S+ramp,.75*bookd); if(x.book>lim-(2+.0625*N)-used) return false; if(cpug&&cpu+x.cpu>32&&N>0)return false; return true;} return S+rec+x.pred<=L-band && room-S-rec-x.pred>=flo; };
    auto go=[&](int id,D at){J&x=js[id]; run.push_back({id,0,t,0}); D wt=max(0.0,t-at); wait+=wt; ws.push_back(wt); wmax=max(wmax,wt); n++; N++; if(today){bookd+=x.book;ramp+=x.book;cpu+=x.cpu;}else rec+=x.pred;};
    while(!q.empty()&&fits(js[q.front().first])){auto h=q.front();q.pop_front();go(h.first,h.second);}
    if(!q.empty()){ size_t lim2=min(q.size(),(size_t)512); for(size_t k=1;k<lim2;){ J&x=js[q[k].first]; if((today?x.book:x.pred)<=1&&fits(x)){auto h=q[k]; q.erase(q.begin()+k); go(h.first,h.second); lim2=min(q.size(),(size_t)512);} else k++; } }
    maxq=max(maxq,(long)q.size()); if(q.size()>20000){div=true;break;} if(xi>=exo.size()&&fut.empty()&&q.empty()&&t>T1)break; if(t>T1+60*86400){div=true;break;} }
  sort(ws.begin(),ws.end()); D p99=ws.empty()?0:ws[(size_t)(.99*(ws.size()-1))];
  printf("%-14s M%.1f L%2.0f b%.0f f%.0f prof%d ext%d cont%-4.1f %s | wait_h %8.0f p99 %6.0fs n %ld maxq %5ld | slice real>L %6.2fh max %5.1f | avail<8 %6.2fh <4 %5.2fh <0 %5.2fh min %6.1f | stretch_h %6.0f%s\n",rule,M,L,band,flo,prof,ext,cont,closed?"closed":"open  ",wait/3600,p99,n,maxq,over/3600,pkmax,av8/3600,av4/3600,av0/3600,mn,stretch/3600,div?" DIV":"");
}
