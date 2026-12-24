.mode column
.headers on
select 'non-null-cpu jobs' k, round(sum(1.0*cpu_reserved*wall_ms)/3.6e6,0) slot_h, round(sum(cpu_user_us+cpu_sys_us)/3.6e9,0) core_h, round(sum(case when (cpu_user_us+cpu_sys_us)/1000.0<0.05*wall_ms then 1.0*cpu_reserved*wall_ms else 0 end)/3.6e6,0) idle_slot_h, round(sum(case when (cpu_user_us+cpu_sys_us)/1000.0<0.05*wall_ms and wall_ms>180000 then 1.0*cpu_reserved*(wall_ms-180000) else 0 end)/3.6e6,0) idle_slot_h_after_3min from confine_runs where started_at_ms>0 and cpu_user_us is not null and parent_scope_id='';
select 'NULL cpu jobs' k, count(*) n, round(sum(wall_ms)/3.6e6,0) run_h, round(sum(1.0*anon_peak_bytes*wall_ms)/3.6e6/1073741824,0) anonGiBh from confine_runs where started_at_ms>0 and cpu_user_us is null;
select terminated_by, count(*) n, round(sum(wall_ms)/3.6e6,0) h from confine_runs where cpu_user_us is null group by 1;
select reserve_basis like 'pinned%' pinned, count(*) n, sum(oom_killed) oom, round(100.0*avg(oom_killed),2) rate from confine_runs where started_at_ms>0 group by 1;
