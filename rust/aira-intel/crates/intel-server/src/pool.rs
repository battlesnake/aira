//! Isolated bounded thread pools for fast deterministic RPCs vs. slow GPU `aira_scout` RPCs.
//!
//! `FastPool` and `ScoutPool` share zero worker threads, queues, or locks so
//! deterministic calls (`aira_inspect`, `aira_docs`, `aira_impact`, `aira_diagnose`,
//! `sync`, `index`) never block behind stalled or saturated GPU `aira_scout` slots.

use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc::{self, RecvTimeoutError, Sender};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::Duration;

use thiserror::Error;

/// Default fast-pool worker count: `(available_parallelism / 2).clamp(2, 4)`
/// so background daemon queries never starve interactive host/WSL2 workloads.
pub fn default_fast_workers() -> usize {
    let available = thread::available_parallelism()
        .map(std::num::NonZeroUsize::get)
        .unwrap_or(4);
    default_fast_workers_for(available)
}

pub fn default_fast_workers_for(available: usize) -> usize {
    (available / 2).clamp(2, 4)
}

type BoxedJob = Box<dyn FnOnce() + Send + 'static>;

#[derive(Debug, Error)]
pub enum PoolError {
    #[error("worker pool shut down")]
    Closed,
    #[error("execution timed out after {0} ms")]
    Timeout(u64),
    #[error("worker panicked: {0}")]
    Panicked(String),
}

struct ActiveGuard {
    counter: Arc<AtomicUsize>,
}

impl ActiveGuard {
    fn acquire(counter: Arc<AtomicUsize>) -> Self {
        counter.fetch_add(1, Ordering::SeqCst);
        Self { counter }
    }
}

impl Drop for ActiveGuard {
    fn drop(&mut self) {
        self.counter.fetch_sub(1, Ordering::SeqCst);
    }
}

/// Bounded worker thread pool with live `in_use` tracking and panic isolation.
pub struct WorkerPool {
    name: &'static str,
    size: usize,
    in_use: Arc<AtomicUsize>,
    queued: Arc<AtomicUsize>,
    sender: Mutex<Option<Sender<BoxedJob>>>,
    workers: Mutex<Vec<JoinHandle<()>>>,
}

impl std::fmt::Debug for WorkerPool {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("WorkerPool")
            .field("name", &self.name)
            .field("size", &self.size)
            .field("in_use", &self.in_use())
            .finish()
    }
}

impl WorkerPool {
    pub fn new(name: &'static str, size: usize) -> Self {
        let size = size.max(1);
        let (tx, rx) = mpsc::channel::<BoxedJob>();
        let rx = Arc::new(Mutex::new(rx));
        let in_use = Arc::new(AtomicUsize::new(0));
        let queued = Arc::new(AtomicUsize::new(0));

        let mut workers = Vec::with_capacity(size);
        for idx in 0..size {
            let rx_clone = Arc::clone(&rx);
            let in_use_clone = Arc::clone(&in_use);
            let queued_clone = Arc::clone(&queued);
            let thread_name = format!("intel-{name}-{idx}");
            let handle = thread::Builder::new()
                .name(thread_name)
                .spawn(move || loop {
                    let job = {
                        let Ok(lock) = rx_clone.lock() else {
                            break;
                        };
                        match lock.recv() {
                            Ok(job) => job,
                            Err(_) => break,
                        }
                    };
                    let _guard = ActiveGuard::acquire(Arc::clone(&in_use_clone));
                    queued_clone.fetch_sub(1, Ordering::SeqCst);
                    let _ = catch_unwind(AssertUnwindSafe(job));
                })
                .expect("spawn worker pool thread");
            workers.push(handle);
        }

        Self {
            name,
            size,
            in_use,
            queued,
            sender: Mutex::new(Some(tx)),
            workers: Mutex::new(workers),
        }
    }

    pub fn size(&self) -> usize {
        self.size
    }

    pub fn in_use(&self) -> usize {
        self.in_use.load(Ordering::SeqCst)
    }

    /// Jobs that wait for a worker.
    pub fn queued(&self) -> usize {
        self.queued.load(Ordering::SeqCst)
    }

    /// Submits a closure to the pool and waits for its result (optionally bounded by `timeout`).
    pub fn execute<F, T>(&self, timeout: Option<Duration>, f: F) -> Result<T, PoolError>
    where
        F: FnOnce() -> T + Send + 'static,
        T: Send + 'static,
    {
        let (res_tx, res_rx) = mpsc::sync_channel::<Result<T, String>>(1);
        let job: BoxedJob = Box::new(move || {
            let outcome = catch_unwind(AssertUnwindSafe(f)).map_err(|payload| {
                if let Some(s) = payload.downcast_ref::<&str>() {
                    (*s).to_string()
                } else if let Some(s) = payload.downcast_ref::<String>() {
                    s.clone()
                } else {
                    "unknown panic payload".to_string()
                }
            });
            let _ = res_tx.send(outcome);
        });

        {
            let guard = self.sender.lock().map_err(|_| PoolError::Closed)?;
            let Some(tx) = guard.as_ref() else {
                return Err(PoolError::Closed);
            };
            self.queued.fetch_add(1, Ordering::SeqCst);
            if tx.send(job).is_err() {
                self.queued.fetch_sub(1, Ordering::SeqCst);
                return Err(PoolError::Closed);
            }
        }

        let received = match timeout {
            Some(dur) => match res_rx.recv_timeout(dur) {
                Ok(r) => r,
                Err(RecvTimeoutError::Timeout) => {
                    return Err(PoolError::Timeout(dur.as_millis() as u64));
                }
                Err(RecvTimeoutError::Disconnected) => return Err(PoolError::Closed),
            },
            None => res_rx.recv().map_err(|_| PoolError::Closed)?,
        };

        received.map_err(PoolError::Panicked)
    }

    /// Closes the work queue and joins all worker threads.
    pub fn shutdown(&self) {
        if let Ok(mut guard) = self.sender.lock() {
            guard.take();
        }
        if let Ok(mut workers) = self.workers.lock() {
            for handle in workers.drain(..) {
                let _ = handle.join();
            }
        }
    }
}

impl Drop for WorkerPool {
    fn drop(&mut self) {
        self.shutdown();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn default_fast_workers_clamps_to_2_through_4() {
        assert_eq!(default_fast_workers_for(1), 2);
        assert_eq!(default_fast_workers_for(2), 2);
        assert_eq!(default_fast_workers_for(4), 2);
        assert_eq!(default_fast_workers_for(6), 3);
        assert_eq!(default_fast_workers_for(8), 4);
        assert_eq!(default_fast_workers_for(16), 4);
        assert_eq!(default_fast_workers_for(32), 4);
    }
}
