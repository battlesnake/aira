set -euo pipefail
for M in 78.55 70.67; do
 if [ $M = 78.55 ]; then Ls="40 44 50"; else Ls="36 40 42 44"; fi
 for L in $Ls; do for cl in 1 0; do
  ./sim today $M $L 0 0 0 $cl; ./sim todaycpunodown $M $L 0 0 0 $cl; ./sim todaycpu $M $L 0 0 0 $cl
  for p in 0 1 2; do ./sim new $M $L $p 0 0 $cl; done
  for p in 1 2; do ./sim new $M $L $p 1 0 $cl; done
 done; done; done
