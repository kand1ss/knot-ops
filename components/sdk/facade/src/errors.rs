use knot_core::errors::PathResolutionError;
use knot_sys::ProcessError;
use std::path::PathBuf;
use thiserror::Error;

#[derive(Debug, Error)]
#[error("failed to send signal to process")]
pub enum SignalError {
    #[error("process error while sending signal: {0:?}")]
    ProcessError(#[from] ProcessError),

    #[error("process not responding to signal")]
    NotResponding,
}

#[derive(Debug, Error)]
pub enum ClientError {
    #[error(transparent)]
    Workspace(#[from] WorkspaceError),

    #[error(transparent)]
    Daemon(#[from] DaemonLifecycleError),

    #[error("daemon request failed")]
    Protocol(#[from] tonic::Status),

    #[error("failed to establish transport channel")]
    Transport(#[from] tonic::transport::Error),

    #[error("filesystem error")]
    Io(#[from] std::io::Error),

    #[error("protocol contract violation")]
    Contract(String),

    #[error("failed to resolve daemon binary path")]
    PathResolution(#[from] PathResolutionError),

    #[error("the daemon rejects a provided revision")]
    WrongRevision,

    #[error("operation is unsupported on this platform")]
    Unsupported,

    #[error("unexpected process inspection error: {0}")]
    Other(#[source] Box<dyn std::error::Error + Send + Sync + 'static>),
}

impl ClientError {
    pub fn context(&self) -> Option<String> {
        match self {
            Self::Workspace(workspace) => workspace.context(),
            Self::Daemon(daemon) => daemon.context(),
            Self::Protocol(status) => Some(status.message().to_string()),
            Self::Transport(e) => Some(e.to_string()),
            Self::Io(e) => Some(e.to_string()),
            Self::Contract(msg) => Some(msg.clone()),
            Self::PathResolution(_) => Some(
                "the OS reported no valid application data directory for the current user"
                    .to_string(),
            ),
            Self::WrongRevision => Some(
                "handshake with the daemon not established, or a revision was changed between calls".to_string()
            ),
            Self::Unsupported => None,
            Self::Other(e) => Some(e.to_string()),
        }
    }

    pub fn solution(&self) -> Option<&'static str> {
        match self {
            Self::Workspace(workspace) => workspace.solution(),
            Self::Daemon(daemon) => daemon.solution(),
            Self::Contract(_) => Some("ensure your CLI and daemon versions match."),
            Self::Transport(_) => {
                Some("the daemon might have crashed. Try running 'knot up' or check logs.")
            }
            Self::Protocol(status) => match status.code() {
                tonic::Code::Unavailable => Some(
                    "the daemon is unreachable. It may have crashed or was shut down. Run 'knot up'.",
                ),
                tonic::Code::Unimplemented => Some(
                    "version mismatch: the daemon does not support this execution. Update your CLI or Daemon.",
                ),
                tonic::Code::FailedPrecondition => {
                    Some("the workspace is not in the correct state to execute this execution.")
                }
                tonic::Code::PermissionDenied => {
                    Some("you do not have the required permissions to execute this request.")
                }
                _ => Some("check the daemon logs for more details using 'knot daemon logs'."),
            },
            Self::Io(e) => match e.kind() {
                std::io::ErrorKind::PermissionDenied => {
                    Some("verify file permissions or run the execution with elevated privileges.")
                }
                std::io::ErrorKind::NotFound => {
                    Some("a required file or directory was not found. check your workspace paths.")
                }
                std::io::ErrorKind::AlreadyExists => Some(
                    "a file or socket already exists where knot is trying to create one. try running 'knot inspect'.",
                ),
                std::io::ErrorKind::AddrInUse => {
                    Some("the required port or IPC socket is already in use by another process.")
                }
                _ => Some("verify disk space and directory permissions."),
            },
            Self::PathResolution(_) => Some(
                "Ensure your environment has a valid \
                home directory configured (e.g. the $HOME variable on Linux/macOS, \
                or a valid user profile on Windows), then retry.",
            ),
            Self::WrongRevision => Some("try executing the command again"),
            Self::Unsupported => None,
            Self::Other(_) => None,
        }
    }
}

#[derive(Debug, Error)]
pub enum WorkspaceError {
    #[error("knot workspace is not initialized")]
    NotInitialized(String),

    #[error("workspace data is corrupted or unreadable")]
    BrokenData(PathBuf),
}

impl WorkspaceError {
    pub fn context(&self) -> Option<String> {
        match self {
            Self::NotInitialized(path) => Some(format!(
                "could not find the '.knot' directory at '{}'",
                path
            )),
            Self::BrokenData(path) => Some(format!(
                "the file '{}' contains unexpected or broken data",
                path.display()
            )),
        }
    }

    pub fn solution(&self) -> Option<&'static str> {
        match self {
            Self::NotInitialized(_) => {
                Some("run 'knot init' to set up a new workspace in this directory.")
            }
            Self::BrokenData(_) => {
                Some("try running 'knot inspect' or delete the corrupted file to recreate it.")
            }
        }
    }
}

#[derive(Debug, Error)]
pub enum DaemonLifecycleError {
    #[error("the knot daemon process encountered an error")]
    ProcessError(#[from] ProcessError),

    #[error("failed to start the knot background daemon")]
    LaunchFailed {
        message: String,
        binary_path: String,
        error: String,
    },
}

impl DaemonLifecycleError {
    pub fn context(&self) -> Option<String> {
        match self {
            Self::ProcessError(e) => Some(e.to_string()),
            Self::LaunchFailed {
                binary_path,
                message,
                error,
            } => Some(format!(
                "attempted to launch '{}'.\ndetails: {}\nsystem error: {}",
                binary_path, message, error
            )),
        }
    }

    pub fn solution(&self) -> Option<&'static str> {
        match self {
            Self::ProcessError(_) => Some("check the daemon logs for more details."),
            Self::LaunchFailed { .. } => {
                Some("ensure the knot executable is present in your PATH or explicitly configured.")
            }
        }
    }
}
