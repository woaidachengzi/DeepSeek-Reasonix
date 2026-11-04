use serde::{Deserialize, Serialize};
use std::ffi::CString;
use std::io;
use std::path::Path;

const MAX_CONTROL_LINE: usize = 1 << 20;

#[derive(Deserialize)]
#[serde(tag = "op", rename_all = "snake_case", deny_unknown_fields)]
pub enum Command {
    Start(Spec),
    Resize { id: u64, columns: i64, rows: i64 },
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Spec {
    path: String,
    args: Vec<String>,
    dir: String,
    env: Vec<String>,
    columns: i64,
    rows: i64,
}

impl Spec {
    pub fn prepare(self) -> io::Result<PreparedSpec> {
        if !Path::new(&self.path).is_absolute()
            || !Path::new(&self.dir).is_absolute()
            || self
                .env
                .iter()
                .any(|entry| entry.split_once('=').is_none_or(|(key, _)| key.is_empty()))
        {
            return Err(invalid());
        }
        let size = size(self.columns, self.rows).ok_or_else(invalid)?;
        let path = cstring(self.path)?;
        let mut argv = Vec::with_capacity(self.args.len() + 1);
        argv.push(path.clone());
        argv.extend(
            self.args
                .into_iter()
                .map(cstring)
                .collect::<io::Result<Vec<_>>>()?,
        );
        let env = self
            .env
            .into_iter()
            .map(cstring)
            .collect::<io::Result<_>>()?;
        Ok(PreparedSpec {
            path,
            argv,
            dir: cstring(self.dir)?,
            env,
            size,
        })
    }
}

pub struct PreparedSpec {
    pub path: CString,
    pub argv: Vec<CString>,
    pub dir: CString,
    pub env: Vec<CString>,
    pub size: libc::winsize,
}

pub fn size(columns: i64, rows: i64) -> Option<libc::winsize> {
    ((1..=1000).contains(&columns) && (1..=500).contains(&rows)).then_some(libc::winsize {
        ws_row: rows as u16,
        ws_col: columns as u16,
        ws_xpixel: 0,
        ws_ypixel: 0,
    })
}

fn cstring(value: String) -> io::Result<CString> {
    CString::new(value).map_err(|_| invalid())
}

pub fn invalid() -> io::Error {
    io::Error::new(
        io::ErrorKind::InvalidData,
        "invalid terminal control message",
    )
}

#[derive(Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum Reply {
    Ready {
        ok: bool,
        #[serde(skip_serializing_if = "Option::is_none")]
        pid: Option<libc::pid_t>,
    },
    Resize {
        id: u64,
        ok: bool,
    },
    Exit {
        code: i32,
    },
}

pub fn encode(reply: Reply) -> io::Result<Vec<u8>> {
    let mut bytes = serde_json::to_vec(&reply).map_err(|_| invalid())?;
    bytes.push(b'\n');
    Ok(bytes)
}

#[derive(Default)]
pub struct Incoming {
    bytes: Vec<u8>,
    scanned: usize,
}

impl Incoming {
    pub fn extend(&mut self, bytes: &[u8]) {
        self.bytes.extend_from_slice(bytes);
    }

    pub fn next(&mut self) -> io::Result<Option<Command>> {
        let Some(relative) = self.bytes[self.scanned..]
            .iter()
            .position(|byte| *byte == b'\n')
        else {
            self.scanned = self.bytes.len();
            return if self.bytes.len() > MAX_CONTROL_LINE {
                Err(invalid())
            } else {
                Ok(None)
            };
        };
        let end = self.scanned + relative;
        if end > MAX_CONTROL_LINE {
            return Err(invalid());
        }
        let command = serde_json::from_slice(&self.bytes[..end]).map_err(|_| invalid())?;
        self.bytes.drain(..=end);
        self.scanned = 0;
        Ok(Some(command))
    }
}
