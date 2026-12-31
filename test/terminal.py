"""Drives undocmd through a pseudo-terminal, the way a person would."""
import fcntl, os, pty, re, select, signal, struct, sys, termios, time

undocmd = sys.argv[1]


class Terminal:
    def __init__(self, *argv):
        self.seen = ""
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.execv(argv[0], argv)
        self.resize(24, 80)

    def resize(self, rows, cols):
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))

    def send(self, text):
        os.write(self.fd, text.encode())

    def expect(self, pattern, timeout=20):
        end = time.time() + timeout
        while True:
            m = re.search(pattern, self.seen)
            if m:
                self.seen = self.seen[m.end():]
                return m
            if not select.select([self.fd], [], [], max(0, end - time.time()))[0]:
                sys.exit("timeout waiting for %r, got %r" % (pattern, self.seen))
            try:
                data = os.read(self.fd, 4096)
            except OSError:
                data = b""
            if not data:
                sys.exit("ended while waiting for %r, got %r" % (pattern, self.seen))
            self.seen += data.decode(errors="replace")

    def end(self):
        while True:
            try:
                if not os.read(self.fd, 4096):
                    break
            except OSError:
                break
        _, status = os.waitpid(self.pid, 0)
        os.close(self.fd)
        return os.WEXITSTATUS(status) if os.WIFEXITED(status) else -os.WTERMSIG(status)


def check(what, got, want):
    if got != want:
        sys.exit("%s: got %r, want %r" % (what, got, want))
    print("ok:", what)


# The command sees a real terminal, reads input and notices a new window size.
t = Terminal(undocmd, "run", sys.executable, "-c", """
import os, signal, sys
print("tty", os.isatty(0), os.isatty(1), os.isatty(2), flush=True)
print("\\033[31mred\\033[0m", flush=True)
def resized(*_):
    print("size", os.get_terminal_size().columns, flush=True)
signal.signal(signal.SIGWINCH, resized)
print("hello", input("name? "), flush=True)
open("a", "w").write("2")
sys.exit(5)
""")
t.expect(r"tty True True True")
t.expect(r"\x1b\[31mred")
t.expect(r"name\? ")
t.resize(40, 123)
t.expect(r"size 123")
t.send("Zuzana\n")
t.expect(r"hello Zuzana")
check("terminal, input, resize, exit code", t.end(), 5)

# Ctrl+C ends the command, exactly once, and undo still works.
t = Terminal(undocmd, "run", sys.executable, "-c", """
import sys, time
open("a", "w").write("3")
print("ready", flush=True)
n = 0
end = time.time() + 20
while time.time() < end:
    try:
        time.sleep(0.5)
        if n: break
    except KeyboardInterrupt:
        n += 1
print("interrupts", n, flush=True)
sys.exit(9)
""")
t.expect("ready")
time.sleep(0.3)
t.send("\x03")
t.expect(r"interrupts 1\b")
t.expect(r"1 changed")
check("Ctrl+C reaches the command once", t.end(), 9)

t = Terminal(undocmd, "run", "/bin/sh", "-c", "echo 4 > a; echo ready; sleep 30")
t.expect("ready")
time.sleep(0.3)
t.send("\x03")
check("Ctrl+C on a plain command", t.end(), 130)

# Ctrl+Z hands the terminal back to the shell, fg continues.
t = Terminal("/usr/bin/env", "TERM=dumb", "/bin/bash", "--norc", "--noprofile", "-i")
t.send("PS1='prompt> '\n")
t.expect(r"\nprompt> ")
t.send("'%s' run /bin/sh -c 'echo go; read x; echo got-$x'\n" % undocmd)
t.expect(r"\ngo")
time.sleep(0.3)
t.send("\x1a")
t.expect(r"Stopped")
t.expect(r"prompt> ")
t.send("echo shell-$((40+2))\n")
t.expect(r"shell-42")
t.send("fg\n")
time.sleep(0.5)
t.send("back\n")
t.expect(r"got-back")
t.expect(r"prompt> ")
t.send("exit 0\n")
check("Ctrl+Z and fg", t.end(), 0)

# The confirmation works in a terminal as well.
for run, want in (("3", "3"), ("2", "2"), ("1", "1")):
    t = Terminal(undocmd, "undo", run)
    t.expect(r"Continue\? \[y/N\] ")
    t.send("y\n")
    t.expect("Done")
    check("undo of run " + run, t.end(), 0)
    check("content", open("a").read().strip(), want)

# A slow snapshot shows how far it is, and cleans up before the command starts.
os.mkdir("slow")
for i in range(20):
    open("slow/%d" % i, "w").write(str(i))
os.environ["UNDOCMD_SLOW"] = "snapshot:100ms"
t = Terminal(undocmd, "run", "/bin/echo", "command output")
t.expect(r"saved \d+ of \d+ files")
t.expect(r"\r\x1b\[Kundocmd: run \d+: protected")
t.expect("command output")
if "saved" in t.seen:
    sys.exit("progress after the command started: %r" % t.seen)
check("progress", t.end(), 0)

# File contents never control the terminal, not even without colours.
del os.environ["UNDOCMD_SLOW"]
os.environ["NO_COLOR"] = "1"
t = Terminal(undocmd, "run", "/bin/sh", "-c", "printf 'x\\033]0;title\\007y\\n' > evil")
check("make a file with escape sequences", t.end(), 0)
t = Terminal(undocmd, "diff")
m = t.expect(r"\+x(.*)y")
if "\x1b" in m.group(1) or "\x07" in m.group(1):
    sys.exit("diff sent an escape sequence: %r" % m.group(1))
check("escape sequences in diff", t.end(), 0)
