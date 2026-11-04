mod manager;
mod manager_direct;
#[cfg(unix)]
mod manager_process;
mod manager_wire;
mod protocol;
#[cfg(unix)]
mod unix;
#[cfg(unix)]
mod unix_worker;
#[cfg(windows)]
mod windows_process;

fn main() {
    let mut args = std::env::args_os().skip(1);
    let result = match (args.next(), args.next(), args.next()) {
        #[cfg(unix)]
        (None, None, None) => unix_worker::run(),
        #[cfg(unix)]
        (Some(mode), None, None) if mode == "--manager" => manager_wire::run(),
        #[cfg(unix)]
        (Some(mode), Some(path), None) if mode == "--manager-direct" => {
            manager_wire::run_direct(std::path::Path::new(&path))
        }
        #[cfg(windows)]
        (Some(mode), None, None) if mode == "--manager-direct-tcp" => {
            manager_wire::run_direct_tcp()
        }
        _ => Err(protocol::invalid()),
    };
    if result.is_err() {
        // OS paths and control input can contain private data.
        eprintln!("terminal worker stopped before completing the session");
        std::process::exit(1);
    }
}
