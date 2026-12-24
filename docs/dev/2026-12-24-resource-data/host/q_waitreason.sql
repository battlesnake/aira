.mode list
.separator ' | '
select 'rows', count(*), 'min_enq', datetime(min(enqueued_at_ms)/1000,'unixepoch','localtime'), 'max_end', datetime(max(ended_at_ms)/1000,'unixepoch','localtime') from confine_runs;
select '--- wait_reason shapes (digits collapsed), top 40';
select n, round(wait_h,1), shape from (
  select count(*) n, sum(wait_ms)/3600000.0 wait_h,
   substr(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(wait_reason,'0','#'),'1','#'),'2','#'),'3','#'),'4','#'),'5','#'),'6','#'),'7','#'),'8','#'),'9','#'),1,110) shape
  from confine_runs group by shape order by wait_h desc limit 40);
select '--- examples containing ceiling';
select wait_ms, wait_reason from confine_runs where wait_reason like '%ceiling%' order by ended_at_ms desc limit 6;
