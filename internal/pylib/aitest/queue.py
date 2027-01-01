"""Ready queue, LPT/2D-fit picking, and fixture-sharing chunk batching."""

import collections, heapq, os
from aitest.protocol import _DEFAULT_TIME_COST
from aitest.worker import _DEFAULT_MAX_TESTS, _env_int, _warn_invalid_env

_BATCH_ENV = "AIRA_AITEST_BATCH_MAX_TESTS"
_DEFAULT_BATCH_MAX_TESTS = 8


def _resolve_batch_cap():
    raw = os.environ.get(_BATCH_ENV)
    if raw is None:
        cap = _DEFAULT_BATCH_MAX_TESTS
    else:
        try:
            cap = int(raw)
        except ValueError:
            cap = 0
        if cap < 1:
            _warn_invalid_env(_BATCH_ENV, raw, 1)
            return 1
    return 1 if cap == 1 else min(cap, max(1, _env_int("AIRA_AITEST_WORKER_MAX_TESTS", _DEFAULT_MAX_TESTS)))


def _cut_chunks(items, key_of, cap):
    segments = []
    for item in items:
        key, mod = key_of(item), item.path
        if segments and segments[-1][0] == key and segments[-1][1] == mod:
            segments[-1][2].append(item.nodeid)
        else:
            segments.append((key, mod, [item.nodeid]))
    chunks, cur, cur_key = [], [], None
    for key, _mod, nodeids in segments:
        if key[3]:
            if cur:
                chunks.append(cur)
                cur = []
            chunks.extend([nid] for nid in nodeids)
            continue
        for start in range(0, len(nodeids), cap):
            piece = nodeids[start:start + cap]
            if cur and cur_key == key and len(cur) + len(piece) <= cap:
                cur.extend(piece)
            else:
                if cur:
                    chunks.append(cur)
                cur, cur_key = list(piece), key
    if cur:
        chunks.append(cur)
    return chunks


def _chunk_time_cost(member_cost, count):
    """A chunk holds one worker for all its members, so declared costs add up. The default
    cost means "not declared", not one second: adding it up would start every batch of
    quick unmarked tests before a fail-fast test or a slow unmarked test, which run alone."""
    return member_cost * count if member_cost > _DEFAULT_TIME_COST else member_cost


class _ReadyQueue:
    """List-compatible ready queue with an O(classes + log n) LPT/2D-fit pick index."""

    __slots__ = ("_order", "_seqs", "_head", "_tail", "_classes", "_source", "_classify", "_source_of")
    __hash__ = None

    def __init__(self, nodeids, classify, source_of):
        self._classify, self._source_of = classify, source_of
        self._order, self._seqs = collections.OrderedDict(), {}
        self._head = self._tail = 0
        self._classes = self._source = None
        for nid in nodeids:
            self.append(nid)

    def __len__(self): return len(self._order)
    def __iter__(self): return iter(self._order.values())
    def __contains__(self, nid): return nid in self._seqs
    def __repr__(self): return "_ReadyQueue(%r)" % (list(self),)
    def __eq__(self, other): return list(self) == list(other) if isinstance(other, (list, tuple, _ReadyQueue)) else NotImplemented

    def append(self, nid):
        seq, self._tail = self._tail, self._tail + 1
        self._order[seq] = nid
        self._seqs.setdefault(nid, []).append(seq)
        self._index(seq, nid)

    def insert(self, index, nid):
        if index != 0:
            raise ValueError("_ReadyQueue.insert supports index 0 only, got %r" % (index,))
        self._head -= 1
        seq = self._head
        self._order[seq] = nid
        self._order.move_to_end(seq, last=False)
        self._seqs.setdefault(nid, []).insert(0, seq)
        self._index(seq, nid)

    def pop(self, index=-1):
        if not self._order:
            raise IndexError("pop from empty list")
        if index not in (0, -1):
            raise ValueError("_ReadyQueue.pop supports index 0 or -1 only, got %r" % (index,))
        return self._drop(next(iter(self._order) if index == 0 else reversed(self._order)))

    def remove(self, nid):
        seqs = self._seqs.get(nid)
        if not seqs:
            raise ValueError("list.remove(x): x not in list")
        self._drop(seqs[0])

    def _drop(self, seq):
        nid = self._order.pop(seq)
        seqs = self._seqs[nid]
        self._seqs.pop(nid) if len(seqs) == 1 else seqs.remove(seq)
        return nid

    def _index(self, seq, nid):
        if self._classes is not None:
            need, cpu, tcost = self._classify(nid)
            heapq.heappush(self._classes.setdefault((need, cpu), []), (-tcost, seq, nid))

    def _live_classes(self):
        source = self._source_of()
        if self._classes is None or len(source) != len(self._source) or any(a is not b for a, b in zip(source, self._source)):
            classes = {}
            for seq, nid in self._order.items():
                need, cpu, tcost = self._classify(nid)
                classes.setdefault((need, cpu), []).append((-tcost, seq, nid))
            for h in classes.values():
                heapq.heapify(h)
            self._classes, self._source = classes, source
        order, emptied = self._order, []
        for cls, heap in self._classes.items():
            while heap and heap[0][1] not in order:
                heapq.heappop(heap)
            if heap:
                yield cls[0], cls[1], heap
            else:
                emptied.append(cls)
        for cls in emptied:
            del self._classes[cls]

    def max_fitting_needs(self, budget, cpu_budget):
        max_need = max_cpu = 0
        for need, cpu, _ in self._live_classes():
            if need <= budget and cpu <= cpu_budget:
                max_need, max_cpu = max(max_need, need), max(max_cpu, cpu)
        return max_need, max_cpu

    def pick(self, budget, cpu_budget, pop):
        best_key = best_heap = None
        for need, cpu, heap in self._live_classes():
            if need <= budget and cpu <= cpu_budget:
                key = (-heap[0][0], need, -heap[0][1])
                if best_key is None or key > best_key:
                    best_key, best_heap = key, heap
        if best_heap is None:
            return None
        _, seq, nid = best_heap[0]
        if pop:
            heapq.heappop(best_heap)
            self._drop(seq)
        return nid
