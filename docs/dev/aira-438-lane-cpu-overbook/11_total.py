from lib import *
rs=runs(); W=[r for r in rs if r.en>T0 and r.cpu is not None]
for n,L in (('small',[r for r in W if r.book<=G]),('large',[r for r in W if r.book>G])):
    print(n,'cpu cores mean over 7 d',round(sum(r.cpu for r in L)/604800,2),'cores per booked slot (time-weighted)',round(sum(r.cpu for r in L if r.ncpu)/sum(r.wall*r.ncpu/1e3 for r in L if r.ncpu),3))
z=[r for r in W if r.ncpu==0]; print('0-slot runs',len(z),'wall s',pct([r.wall/1e3 for r in z]),'cores',pct([r.cpu/(r.wall/1e3) for r in z if r.wall>200]))
