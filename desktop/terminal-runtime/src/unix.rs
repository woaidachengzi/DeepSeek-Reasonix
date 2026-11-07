use crate::protocol::PreparedSpec;
use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::ptr;
use std::time::{Duration, Instant};

pub fn nonblocking(fd: RawFd) -> io::Result<()> {
    // SAFETY: fcntl uses only the supplied descriptor and scalar flags.
    unsafe {
        let flags = libc::fcntl(fd, libc::F_GETFL);
        if flags < 0 || libc::fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) < 0 {
            return Err(io::Error::last_os_error());
        }
    }
    Ok(())
}

pub fn cloexec(fd: RawFd) -> io::Result<()> {
    // SAFETY: fcntl uses only the supplied descriptor and scalar flags.
    if unsafe { libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC) } < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

pub fn read(fd: RawFd, bytes: &mut [u8]) -> io::Result<usize> {
    // SAFETY: bytes describes a writable region for the duration of read.
    let count = unsafe { libc::read(fd, bytes.as_mut_ptr().cast(), bytes.len()) };
    count_result(count)
}

pub fn write(fd: RawFd, bytes: &[u8]) -> io::Result<usize> {
    // SAFETY: bytes describes a readable region for the duration of write.
    let count = unsafe { libc::write(fd, bytes.as_ptr().cast(), bytes.len()) };
    count_result(count)
}

fn count_result(count: libc::ssize_t) -> io::Result<usize> {
    if count < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(count as usize)
    }
}

pub fn poll(fds: &mut [libc::pollfd], timeout_ms: i32) -> io::Result<()> {
    loop {
        // SAFETY: poll has exclusive access to a correctly sized array.
        if unsafe { libc::poll(fds.as_mut_ptr(), fds.len() as libc::nfds_t, timeout_ms) } >= 0 {
            return Ok(());
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return Err(error);
        }
    }
}

pub fn fd(fd: RawFd, events: i16) -> libc::pollfd {
    libc::pollfd {
        fd,
        events,
        revents: 0,
    }
}

// Exit readiness never reaps the child. Each caller owns its wait and can
// still signal the shell's group before releasing the group leader's PID.
pub(crate) struct ChildExit {
    event: Option<OwnedFd>,
    retry: Duration,
}

impl ChildExit {
    pub(crate) fn watch(pid: libc::pid_t) -> Self {
        Self {
            event: child_exit_fd(pid).ok(),
            retry: Duration::from_millis(5),
        }
    }

    pub(crate) fn wait(&mut self, deadline: Instant) {
        // Recheck the actual child status even if a late registration missed
        // the exit edge or the kernel does not provide an exit descriptor.
        let check_at = deadline.min(Instant::now() + self.retry);
        if let Some(fd) = &self.event {
            loop {
                let remaining = check_at.saturating_duration_since(Instant::now());
                if remaining.is_zero() {
                    return;
                }
                match wait_exit_event(fd.as_raw_fd(), remaining) {
                    Ok(true) => {
                        self.event.take();
                        // Darwin may post NOTE_EXIT just before wait can reap.
                        self.retry = Duration::from_micros(250);
                        return;
                    }
                    Ok(false) => return,
                    Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
                    Err(_) => {
                        self.event.take();
                        break;
                    }
                }
            }
        }
        std::thread::sleep(check_at.saturating_duration_since(Instant::now()));
    }
}

#[cfg(target_os = "macos")]
fn child_exit_fd(pid: libc::pid_t) -> io::Result<OwnedFd> {
    // SAFETY: kqueue takes no arguments and returns a new descriptor.
    let queue = unsafe { libc::kqueue() };
    if queue < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: the successful kqueue call gave this code sole ownership.
    let queue = unsafe { OwnedFd::from_raw_fd(queue) };
    cloexec(queue.as_raw_fd())?;
    let change = libc::kevent {
        ident: pid as libc::uintptr_t,
        filter: libc::EVFILT_PROC,
        flags: libc::EV_ADD | libc::EV_ONESHOT,
        fflags: libc::NOTE_EXIT,
        data: 0,
        udata: ptr::null_mut(),
    };
    // SAFETY: change describes one registration. No events are read here.
    let result = unsafe {
        libc::kevent(
            queue.as_raw_fd(),
            &change,
            1,
            ptr::null_mut(),
            0,
            ptr::null(),
        )
    };
    if result < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(queue)
}

#[cfg(target_os = "linux")]
fn child_exit_fd(pid: libc::pid_t) -> io::Result<OwnedFd> {
    // SAFETY: pidfd_open takes a PID and flags and returns a CLOEXEC descriptor.
    let fd = unsafe { libc::syscall(libc::SYS_pidfd_open, pid, 0) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: the successful syscall gave this code sole ownership.
    Ok(unsafe { OwnedFd::from_raw_fd(fd as RawFd) })
}

#[cfg(not(any(target_os = "macos", target_os = "linux")))]
fn child_exit_fd(_pid: libc::pid_t) -> io::Result<OwnedFd> {
    Err(io::ErrorKind::Unsupported.into())
}

#[cfg(any(target_os = "macos", target_os = "linux"))]
fn wait_exit_event(process: RawFd, remaining: Duration) -> io::Result<bool> {
    let timeout = libc::timespec {
        tv_sec: remaining.as_secs() as libc::time_t,
        tv_nsec: remaining.subsec_nanos().into(),
    };
    #[cfg(target_os = "macos")]
    // SAFETY: kevent writes at most one event and reads an initialized timeout.
    let result = unsafe {
        let mut event = std::mem::MaybeUninit::<libc::kevent>::uninit();
        libc::kevent(process, ptr::null(), 0, event.as_mut_ptr(), 1, &timeout)
    };
    #[cfg(target_os = "linux")]
    // SAFETY: ppoll receives one writable descriptor and a valid timeout.
    let result = unsafe { libc::ppoll(&mut fd(process, libc::POLLIN), 1, &timeout, ptr::null()) };
    if result < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(result != 0)
}

#[cfg(not(any(target_os = "macos", target_os = "linux")))]
fn wait_exit_event(_process: RawFd, _remaining: Duration) -> io::Result<bool> {
    Err(io::ErrorKind::Unsupported.into())
}

pub fn resize(master: RawFd, size: &libc::winsize) -> bool {
    // SAFETY: TIOCSWINSZ reads the initialized winsize for the call.
    unsafe { libc::ioctl(master, libc::TIOCSWINSZ, size) == 0 }
}

fn pipe() -> io::Result<(OwnedFd, OwnedFd)> {
    let mut pair = [-1; 2];
    // SAFETY: pipe initializes both entries on success.
    if unsafe { libc::pipe(pair.as_mut_ptr()) } < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: the worker owns both new descriptors returned by pipe.
    let (input, output) = unsafe { (OwnedFd::from_raw_fd(pair[0]), OwnedFd::from_raw_fd(pair[1])) };
    cloexec(input.as_raw_fd())?;
    cloexec(output.as_raw_fd())?;
    Ok((input, output))
}

fn pty(mut size: libc::winsize) -> io::Result<(OwnedFd, OwnedFd)> {
    let (mut master, mut slave) = (-1, -1);
    // SAFETY: openpty fills two out descriptors and accepts null optional name/termios.
    if unsafe {
        libc::openpty(
            &mut master,
            &mut slave,
            ptr::null_mut(),
            ptr::null_mut(),
            &mut size,
        )
    } < 0
    {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: the worker owns both new descriptors returned by openpty.
    let (master, slave) = unsafe { (OwnedFd::from_raw_fd(master), OwnedFd::from_raw_fd(slave)) };
    cloexec(master.as_raw_fd())?;
    cloexec(slave.as_raw_fd())?;
    nonblocking(master.as_raw_fd())?;
    Ok((master, slave))
}

fn pointers(values: &[CString]) -> Vec<*const libc::c_char> {
    values
        .iter()
        .map(|value| value.as_ptr())
        .chain([ptr::null()])
        .collect()
}

pub struct Started {
    pub exec_status: OwnedFd,
    pub child: Child,
}

pub fn start(
    spec: &PreparedSpec,
    control_input: RawFd,
    control_output: RawFd,
) -> io::Result<Started> {
    let (master, slave) = pty(spec.size)?;
    let (status, child_status) = pipe()?;
    nonblocking(status.as_raw_fd())?;
    let argv = pointers(&spec.argv);
    let env = pointers(&spec.env);
    let pid = unsafe { libc::fork() };
    if pid < 0 {
        return Err(io::Error::last_os_error());
    }
    if pid == 0 {
        // The worker has no threads. The child only uses async-signal-safe
        // system calls and prebuilt pointers until execve or _exit.
        unsafe {
            libc::close(master.as_raw_fd());
            libc::close(status.as_raw_fd());
            libc::close(control_input);
            libc::close(control_output);
            let slave = slave.as_raw_fd();
            #[cfg(target_os = "macos")]
            let controlling_tty = libc::TIOCSCTTY.into();
            #[cfg(not(target_os = "macos"))]
            let controlling_tty = libc::TIOCSCTTY;
            if libc::setsid() >= 0
                && libc::ioctl(slave, controlling_tty, 0) >= 0
                && libc::dup2(slave, libc::STDIN_FILENO) >= 0
                && libc::dup2(slave, libc::STDOUT_FILENO) >= 0
                && libc::dup2(slave, libc::STDERR_FILENO) >= 0
                && libc::chdir(spec.dir.as_ptr()) == 0
            {
                libc::close(slave);
                libc::signal(libc::SIGPIPE, libc::SIG_DFL);
                libc::execve(spec.path.as_ptr(), argv.as_ptr(), env.as_ptr());
            }
            let marker = [1u8];
            libc::write(
                child_status.as_raw_fd(),
                marker.as_ptr().cast(),
                marker.len(),
            );
            libc::_exit(127);
        }
    }
    Ok(Started {
        exec_status: status,
        child: Child {
            pid,
            master: Some(master),
        },
    })
}

pub struct Child {
    pid: libc::pid_t,
    master: Option<OwnedFd>,
}

impl Child {
    pub fn pid(&self) -> libc::pid_t {
        self.pid
    }

    pub fn master_fd(&self) -> RawFd {
        self.master.as_ref().expect("owned PTY master").as_raw_fd()
    }

    pub fn try_reap(&mut self) -> io::Result<Option<i32>> {
        let mut info = unsafe { std::mem::zeroed::<libc::siginfo_t>() };
        // SAFETY: waitid writes to info and observes only our direct child.
        let result = unsafe {
            libc::waitid(
                libc::P_PID,
                self.pid as libc::id_t,
                &mut info,
                libc::WEXITED | libc::WNOHANG | libc::WNOWAIT,
            )
        };
        if result < 0 {
            let error = io::Error::last_os_error();
            if error.kind() == io::ErrorKind::Interrupted {
                return Ok(None);
            }
            if error.raw_os_error() == Some(libc::ECHILD) {
                self.pid = 0;
            }
            return Err(error);
        }
        // SAFETY: waitid populated info, or left the pre-zeroed structure empty.
        if unsafe { info.si_pid() } == 0 {
            return Ok(None);
        }
        // Do not signal a numeric process group after reaping its leader.
        // Keeping the exited child waitable prevents its PID being reused.
        self.kill_group();
        let mut status = 0;
        // SAFETY: status is writable, and only this worker can reap the child.
        let result = unsafe { libc::waitpid(self.pid, &mut status, libc::WNOHANG) };
        if result == self.pid {
            self.pid = 0;
            return Ok(Some(if libc::WIFEXITED(status) {
                libc::WEXITSTATUS(status)
            } else {
                -1
            }));
        }
        if result == 0 {
            return Ok(None);
        }
        let error = io::Error::last_os_error();
        if error.raw_os_error() == Some(libc::ECHILD) {
            self.pid = 0;
        }
        if error.kind() == io::ErrorKind::Interrupted {
            Ok(None)
        } else {
            Err(error)
        }
    }

    fn kill_group(&self) {
        // SAFETY: the child PID stays owned until a successful wait, and the
        // child makes itself leader of its controlling session before exec.
        unsafe {
            libc::kill(-self.pid, libc::SIGKILL);
        }
    }

    pub fn stop_and_reap(&mut self) -> io::Result<i32> {
        debug_assert!(self.pid > 0);
        let mut exit = ChildExit::watch(self.pid);
        // The child may still be between fork and setsid. Signal it directly
        // too, and signal the group again before reaping an observed exit.
        unsafe {
            libc::kill(self.pid, libc::SIGKILL);
        }
        self.kill_group();
        // Darwin can keep an exiting child waiting for pending slave output
        // while the master remains open. Forced shutdown discards that output
        // by closing the master before waiting. Natural exits still drain it.
        self.master.take();
        let deadline = Instant::now() + Duration::from_millis(750);
        loop {
            if let Some(code) = self.try_reap()? {
                return Ok(code);
            }
            if Instant::now() >= deadline {
                return Err(io::Error::other("terminal shell did not exit"));
            }
            exit.wait(deadline);
        }
    }
}

impl Drop for Child {
    fn drop(&mut self) {
        if self.pid > 0 {
            let _ = self.stop_and_reap();
        }
    }
}
