use std::io;

#[cfg(unix)]
#[path = "unix_worker_protocol.rs"]
mod worker;
#[cfg(unix)]
pub use worker::*;

pub fn invalid() -> io::Error {
    io::Error::new(
        io::ErrorKind::InvalidData,
        "invalid terminal control message",
    )
}
