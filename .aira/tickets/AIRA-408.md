---
{"schema":1,"id":"AIRA-408","project":"aira","title":"Without sysmon, the VRAM sampler still launches nvidia-smi every 2 s","status":"planned","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":[],"hold":true,"relations":[]}
---
P3, from the AIRA-406 reviews. On a machine with no sysmon state file and a healthy nvidia-smi, the sampler launches it every 2 s once a --vram job has been requested, and on WSL2 each launch leaks about 6 KB of Windows kernel memory. Sampling only while a --vram job is queued or running would cut most of it.
