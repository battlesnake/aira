.headers on
.mode list
select substr(owner,1,3) pfx, count(*) n, count(distinct owner) owners from confine_runs group by 1 order by 2 desc limit 30;
select case when owner glob 'cc-*' then 'cc-' when owner glob '@cwd-*' then '@cwd-' when owner glob 'codex*' then 'codex' when owner glob 'agy*' then 'agy' when owner glob 'oc-*' then 'oc-' when owner='' then '(empty)' when length(owner)=64 then 'hex64' else 'other' end cls, count(*) n, count(distinct owner) owners, round(sum(wait_ms)/3.6e6,1) wait_h, round(sum(wall_ms)/3.6e6,1) wall_h from confine_runs group by 1 order by 2 desc;
select owner, count(*) n from confine_runs where not (owner glob 'cc-*' or owner glob '@cwd-*' or length(owner)=64) group by 1 order by 2 desc limit 40;
select length(command_key) l, count(*) from confine_runs group by 1 order by 2 desc limit 10;
select count(distinct command_key) keys, count(distinct repo) repos, count(distinct repo||'|'||command_key) repokeys from confine_runs;
select phase, count(*) from confine_runs group by 1 order by 2 desc limit 10;
select substr(label,1,12) l, count(*) from confine_runs group by 1 order by 2 desc limit 10;
select scope_integrity, count(*) from confine_runs group by 1 order by 2 desc limit 10;
select count(*) n, sum(booked_bytes<cap_bytes) booked_lt_cap, sum(booked_bytes=cap_bytes) eq, sum(booked_bytes>cap_bytes) gt from confine_runs where started_at_ms>0;
select count(*) n_started_before_enq from confine_runs where started_at_ms>0 and started_at_ms<enqueued_at_ms;
select count(*) n, sum(abs((started_at_ms-enqueued_at_ms)-wait_ms)>1000) wait_mismatch, sum(abs((ended_at_ms-started_at_ms)-wall_ms)>1000) wall_mismatch from confine_runs where started_at_ms>0;
select 'nested', count(*), sum(started_at_ms=0) from confine_runs where parent_scope_id<>'';
select kind, count(distinct signature) sigs, count(distinct command_key) keys, min(at), max(at) from confine_peak_history group by 1;
