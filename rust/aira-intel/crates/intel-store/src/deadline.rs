//! The deadline of the request that the current thread is serving.
//!
//! The server sets it around one read. [`crate::SqliteIndexStore`] checks it before every
//! lookup, so any loop that asks the index stops soon after it, and a repo plugin gets no more
//! time than is left. covers: AIRA-429

use std::cell::Cell;
use std::time::Instant;

use crate::StoreError;

#[derive(Clone, Copy)]
struct Current {
    at: Instant,
    missed: bool,
}

thread_local! {
    static CURRENT: Cell<Option<Current>> = const { Cell::new(None) };
}

/// Sets the deadline of this thread until it is dropped.
#[must_use]
pub struct DeadlineScope {
    previous: Option<Current>,
}

impl DeadlineScope {
    pub fn enter(at: Instant) -> Self {
        Self {
            previous: CURRENT.replace(Some(Current { at, missed: false })),
        }
    }

    /// Whether a lookup was refused, so the answer built in this scope can lack something.
    pub fn missed(&self) -> bool {
        CURRENT.get().is_some_and(|c| c.missed)
    }
}

impl Drop for DeadlineScope {
    fn drop(&mut self) {
        CURRENT.set(self.previous);
    }
}

/// The time for a subprocess: `limit_ms`, or what is left until the deadline of this thread.
/// Rounded up, so that [`check_deadline`] refuses after a subprocess that used it all.
pub fn within_deadline_ms(limit_ms: u64) -> u64 {
    CURRENT.get().map_or(limit_ms, |c| {
        let left = c.at.saturating_duration_since(Instant::now()).as_millis();
        limit_ms.min(u64::try_from(left).unwrap_or(u64::MAX).saturating_add(1))
    })
}

/// The deadline of this thread, for the threads that work for it: they do not know it.
pub fn current_deadline() -> Option<Instant> {
    CURRENT.get().map(|c| c.at)
}

/// Refuses the lookup if the deadline of this thread has passed.
pub fn check_deadline() -> Result<(), StoreError> {
    match CURRENT.get() {
        Some(c) if c.missed || Instant::now() >= c.at => {
            CURRENT.set(Some(Current { missed: true, ..c }));
            Err(StoreError::DeadlineExceeded)
        }
        _ => Ok(()),
    }
}
