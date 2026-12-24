.headers on
.mode list
select count(*) n, min(enqueued_at_ms) mn, max(ended_at_ms) mx, datetime(min(enqueued_at_ms)/1000,'unixepoch') t0, datetime(max(ended_at_ms)/1000,'unixepoch') t1 from confine_runs;
select count(*) n_nested from confine_runs where parent_scope_id<>'';
select count(*) never_ran from confine_runs where started_at_ms=0;
select 'null_anon', sum(anon_peak_bytes is null), 'null_cg', sum(cgroup_peak_bytes is null), 'null_cpuu', sum(cpu_user_us is null), 'null_cpus', sum(cpu_sys_us is null), 'null_rss', sum(rusage_maxrss_bytes is null), 'zero_booked', sum(booked_bytes=0), 'zero_cap', sum(cap_bytes=0), 'zero_cpures', sum(cpu_reserved=0), 'zero_wall', sum(wall_ms=0), 'zero_wait', sum(wait_ms=0) from confine_runs;
select admit_outcome, count(*) n, sum(started_at_ms=0) never, sum(wait_ms)/3.6e6 wait_h, sum(wall_ms)/3.6e6 wall_h from confine_runs group by 1 order by 2 desc;
select reserve_basis, parent_scope_id<>'' nested, count(*) n, sum(booked_bytes=0) zb, sum(cap_bytes=0) zc, sum(anon_peak_bytes is null) na, sum(wait_ms)/3.6e6 wait_h, sum(wall_ms)/3.6e6 wall_h from confine_runs group by 1,2 order by 3 desc;
select containment, count(*) from confine_runs group by 1;
select terminated_by, count(*), sum(oom_killed), sum(timed_out) from confine_runs group by 1 order by 2 desc;
select wait_reason, count(*) n, sum(wait_ms)/3.6e6 wait_h from confine_runs group by 1 order by 3 desc limit 40;
select date(enqueued_at_ms/1000,'unixepoch') d, count(*) n, sum(parent_scope_id<>'') nested, round(sum(wait_ms)/3.6e6,1) wait_h, round(sum(wall_ms)/3.6e6,1) wall_h from confine_runs group by 1 order by 1;
select cpu_reserved, count(*) from confine_runs group by 1 order by 2 desc limit 20;
select count(*) n_hist, min(at), max(at) from confine_peak_history;
select kind, count(*), sum(peak_rss is null), sum(anon_peak is null), sum(oom) from confine_peak_history group by 1;
select * from confine_session_tiers limit 5;
select count(*) from confine_session_tiers;
