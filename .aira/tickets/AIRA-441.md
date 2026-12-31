---
{"schema":1,"id":"AIRA-441","project":"aira","title":"MCP rule 1 says no MCP tool launches a confined job, but aira_impact diff_diagnostics starts confined checkers","status":"planned","kind":"chore","severity":"P3","assignee":null,"milestone":null,"labels":[],"hold":true,"relations":[]}
---
The always-loaded rule 1 (cmd/aira/mcp.go) says 'This MCP server has no tool that launches a confined job', and core.AdmissionRule next to it names intel diff_diagnostics. Inexact since AIRA-423. Reword: no tool that launches YOUR command under confine. The guide topic about says the same. Found in the review of AIRA-439.
