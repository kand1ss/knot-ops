use std::{error, io};
use thiserror::Error;

/// Represents errors that can occur during a process-related operation.
///
/// # Variants
///
/// * `NotRunning`: Indicates that the process is not currently running.
///
/// * `Mismatch { expected, actual }`: Indicates that there is a mismatch
///   in the process name. It provides details about the expected process
///   name and the actual process name encountered during the operation.
#[derive(Debug, Error)]
pub enum ProcessError {
    #[error("process is not running")]
    NotRunning,

    #[error("process name mismatch: expected '{expected}', got '{actual}'")]
    Mismatch { expected: String, actual: String },

    #[error("process reused")]
    Reused,

    #[error("io error")]
    Io(#[from] io::Error),

    #[error("process information is unsupported on this platform")]
    Unsupported,

    #[error("failed to query process information: {0}")]
    Other(#[source] Box<dyn error::Error + Send + Sync + 'static>),
}

impl From<sysinfo::Error> for ProcessError {
    fn from(err: sysinfo::Error) -> Self {
        match err {
            sysinfo::Error::Unsupported => Self::Unsupported,
            sysinfo::Error::Io(err) => Self::Io(err),
            sysinfo::Error::Other(err) => Self::Other(err),
        }
    }
}
