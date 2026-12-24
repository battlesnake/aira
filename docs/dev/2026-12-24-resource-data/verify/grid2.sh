set -euo pipefail
for M in 78.55 70.67; do
 L=44; [ $M = 78.55 ] || L=40
 for p in 0 1 2; do
  ./sim2 today $M $L $p 1 0 1; ./sim2 todaycpu $M $L $p 1 0 1; ./sim2 new $M $L $p 1 0 1
  ./sim2 new $M $L $p 1 0 1 12 12; ./sim2 new $M $L $p 1 0 1 16 16; ./sim2 grow $M $L $p 1 0 1 4 8;  ./sim2 grow $M $L $p 1 0 1 2 8; ./sim2 growhalf $M $L $p 1 0 1 6 8
 done
 for c in 10 12 14; do ./sim2 today $M $L 1 1 $c 1; ./sim2 new $M $L 1 1 $c 1; ./sim2 grow $M $L 1 1 $c 1 4 8; done
done
