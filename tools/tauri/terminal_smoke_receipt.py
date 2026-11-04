"""Fixed acceptance contract shared by the packaged terminal smoke runners."""


def validate_receipt(receipt, backend=None):
    fields = ("ok", "realWebViewIPC", "xtermInputEvent", "realTTY", "utf8AnsiPainted", "explicitCreateOnly",
              "collapseSamePTY", "explicitContextOnly", "closePIDGone", "switchRetainedSamePTY",
              "switchRejectedForeignTerminal", "noModelHistory")
    if not isinstance(receipt, dict) or any(receipt.get(key) is not True for key in fields):
        raise RuntimeError("native integrated terminal receipt incomplete")
    if backend is not None and receipt.get("backend") != backend:
        raise RuntimeError("native integrated terminal backend does not match the probe")
    pid = receipt.get("shutdownPID")
    if type(pid) is not int or not 1 < pid < 2**31:
        raise RuntimeError("native terminal shutdown PID invalid")
    return pid
