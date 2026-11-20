"""A credential-free Docker workload for the exact commands approved by PatchLoop."""
import asyncio
from contextlib import asynccontextmanager
import os
from pathlib import Path
import socket
import struct
import subprocess
import time

from acp_executor.evidence import atomic_json
from acp_executor.native_command import CHUNK, ENDPOINT, HEADER, MAX_REQUEST, decode_request
from acp_executor.resources import Docker, DockerError, DockerNotSent, OwnershipError, check_resource, inventory, observed_new_start, stop_container, stopped

ENTRYPOINT = "/opt/acp/venv/patchloop-main/bin/python"
ARGUMENTS = ["-I", "-S", "/opt/acp/native_command.py", "workload"]


class ToolSetupError(DockerError):
    pass


class ToolCleanupError(DockerError):
    pass


def create_once(docker, owner, plan, intent, kind, args, deadline, cancelled):
    """A lost CLI response is not authority to send a second create."""
    name = plan["names"][kind]
    if cancelled.is_set() or time.monotonic() >= deadline:
        raise ToolSetupError("tool preparation deadline expired")
    pending = {**plan, "create": "unknown", "creating_kind": kind}
    atomic_json(intent, pending)
    try:
        if cancelled.is_set() or time.monotonic() >= deadline:
            raise DockerNotSent("tool preparation deadline expired")
        docker.run(*args)
    except DockerNotSent as exc:
        # Restore the last journaled state only when no request could have
        # reached Docker. In particular, keep any already observed volume.
        atomic_json(intent, plan)
        raise ToolSetupError("tool preparation cancelled before dispatch") from exc
    except DockerError as exc:
        if not isinstance(exc.__cause__, subprocess.TimeoutExpired):
            raise
    while not cancelled.is_set() and time.monotonic() < deadline:
        try:
            obj = docker.inspect(kind, name)
        except DockerError:
            obj = None
        if obj is not None:
            check_resource(owner, pending, kind, obj)
            plan.update(pending)
            return obj
        cancelled.wait(min(.2, max(0, deadline - time.monotonic())))
    raise ToolSetupError(f"owned {kind} create outcome is unknown")


def tool_plan(owner, image, image_id, workspace, limits, user, internal):
    project = owner.project("tools")
    names = {"container": project + "-main", "volume": project + "-scratch"}
    return {
        "owner": owner.as_dict(), "project": project, "role": "tools", "names": names,
        "image": image, "image_id": image_id, "user": user, **limits,
        "mounts": [
            {"type": "volume", "source": owner.project("agent") + "-scratch", "target": workspace},
            {"type": "volume", "source": names["volume"], "target": "/tmp"},
        ],
        "task_network": owner.project("agent") + "-net", "network_internal": internal,
        "create": "not_requested", "start": "not_requested",
    }


def create_tool_container(environment, deadline, cancelled, hard_deadline):
    docker, owner, main = Docker(deadline=deadline), environment.acp_owner, environment.acp_plan
    workspace = environment.acp_policy["workspace"]
    limits = {key: main[key] for key in ("nano_cpus", "memory_bytes", "pids_limit")}
    plan = tool_plan(owner, main["image"], main["image_id"], workspace, limits,
                     environment.acp_agent_user, main["network_internal"])
    intent = environment.acp_shared / "intents/tools.json"
    if (environment.acp_shared / "watchdog-stop.json").exists() or intent.exists():
        raise OwnershipError("native command creation is already sealed")
    volume = docker.inspect("volume", main["names"]["volume"])
    if volume is None:
        raise OwnershipError("native checkout volume is missing")
    check_resource(owner, main, "volume", volume)
    network = docker.inspect("network", plan["task_network"])
    if network is None:
        raise OwnershipError("native task network is missing")
    check_resource(owner, main, "network", network)
    if inventory(docker, owner, [plan], scan_owner=False):
        raise OwnershipError("native command resource already exists")
    labels = [arg for k, v in owner.labels("tools").items() for arg in ("--label", k + "=" + v)]
    volume_name = plan["names"]["volume"]
    create_once(docker, owner, plan, intent, "volume", ("volume", "create", *labels, volume_name), deadline, cancelled)
    if cancelled.is_set() or time.monotonic() >= deadline or (environment.acp_shared / "watchdog-stop.json").exists():
        raise OwnershipError("native command creation was cancelled")
    current = create_once(docker, owner, plan, intent, "container", (
        "create", "--pull", "never", "--name", plan["names"]["container"], *labels,
        "--network", plan["task_network"], "--read-only", "--cap-drop", "ALL", "--init", "--interactive",
        "--security-opt", "no-new-privileges:true", "--user", plan["user"],
        "--cpus", str(limits["nano_cpus"] / 1e9), "--memory", str(limits["memory_bytes"]),
        "--memory-swap", str(limits["memory_bytes"]),
        *(["--pids-limit", str(limits["pids_limit"])] if limits["pids_limit"] is not None else []),
        "--log-driver", "none", "--mount", f"type=volume,source={main['names']['volume']},target={workspace},volume-nocopy",
        "--mount", f"type=volume,source={volume_name},target=/tmp",
        "--workdir", workspace, "--entrypoint", ENTRYPOINT, main["image_id"], *ARGUMENTS,
    ), deadline, cancelled)
    plan["create"] = "completed"
    atomic_json(intent, plan)
    return ToolContainer(owner, plan, current["Id"], intent, workspace, hard_deadline)


class ToolContainer:
    def __init__(self, owner, plan, container, intent, workspace, hard_deadline=float("inf")):
        self.owner, self.plan, self.container = owner, plan, container
        self.intent, self.workspace = intent, workspace
        self.lock = asyncio.Lock()
        self.failed = False
        self.hard_deadline = hard_deadline
        self.recovery = None

    def inspect(self, docker=None):
        obj = (docker or Docker()).inspect("container", self.container)
        if obj is None:
            raise OwnershipError("native command container disappeared")
        check_resource(self.owner, self.plan, "container", obj)
        return obj

    async def settle(self, spawn, previous):
        # Reap the sole start issuer before checking its positive Docker acknowledgement.
        try:
            process = await spawn
            if process.returncode is None:
                try:
                    process.kill()
                except ProcessLookupError:
                    pass
            await process.communicate()
            until = min(self.hard_deadline, time.monotonic() + 90)
            docker = Docker(deadline=until)
            while time.monotonic() < until:
                try:
                    obj = await asyncio.to_thread(self.inspect, docker)
                    if observed_new_start(obj, previous):
                        await asyncio.to_thread(stop_container, docker, self.owner, self.plan, obj)
                        final = await asyncio.to_thread(self.inspect, docker)
                        if stopped(final) and final["State"].get("StartedAt") == obj["State"]["StartedAt"]:
                            self.plan["start"] = "completed"
                            atomic_json(self.intent, self.plan)
                            return
                except DockerError:
                    pass
                await asyncio.sleep(.1)
            raise ToolCleanupError("native command start or stop is unconfirmed")
        except Exception:
            self.failed = True
            raise

    async def run(self, data, reader, writer):
        request = decode_request(data, self.workspace)
        if self.failed or self.lock.locked() or (self.recovery and not self.recovery.done()):
            raise DockerError("native command container is unavailable or busy")
        async with self.lock:
            before = await asyncio.to_thread(self.inspect)
            if not stopped(before) or (self.intent.parent.parent / "watchdog-stop.json").exists():
                raise OwnershipError("native command cannot start")
            previous = before["State"].get("StartedAt")
            # An earlier start cannot acknowledge this invocation after a crash.
            self.plan.update(start="unknown", previous_start=previous)
            atomic_json(self.intent, self.plan)
            spawn = asyncio.create_task(asyncio.create_subprocess_exec(
                "docker", "start", "--attach", "--interactive", self.container,
                stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
            ))

            async def pump(stream, kind):
                while block := await stream.read(CHUNK):
                    writer.write(HEADER.pack(kind, len(block)) + block)
                    await writer.drain()

            async def attach():
                process.stdin.write(data + b"\n")
                await process.stdin.drain()
                process.stdin.close()
                await asyncio.gather(pump(process.stdout, b"O"), pump(process.stderr, b"E"))
                await process.wait()

            streams = []
            try:
                process = await asyncio.shield(spawn)
                attached = asyncio.create_task(attach())
                disconnected = asyncio.create_task(reader.read(1))
                streams = [attached, disconnected]
                done, _ = await asyncio.wait((attached, disconnected), timeout=request["timeout"],
                                             return_when=asyncio.FIRST_COMPLETED)
                if attached not in done:
                    raise DockerError("native command cancelled" if disconnected in done else "native command timed out")
                await attached
                obj = await asyncio.to_thread(self.inspect)
                if not stopped(obj) or not observed_new_start(obj, previous):
                    raise DockerError("native command exit could not be confirmed")
                exit_code = obj["State"]["ExitCode"]
                if not 0 <= exit_code <= 255:
                    raise DockerError("invalid native command exit")
                self.plan["start"] = "completed"
                atomic_json(self.intent, self.plan)
                return exit_code
            except BaseException:
                # A cancelled docker CLI alone does not stop the remote workload.
                async def recover():
                    for task in streams:
                        task.cancel()
                    await asyncio.gather(*streams, return_exceptions=True)
                    await self.settle(spawn, previous)
                self.recovery = asyncio.create_task(recover())
                await asyncio.shield(self.recovery)
                raise
            finally:
                for task in streams:
                    task.cancel()
                await asyncio.gather(*streams, return_exceptions=True)


@asynccontextmanager
async def command_bridge(tool, logs_dir, client_uid=10001):
    if tool is None:
        yield
        return
    active = set()
    accepting = True
    async def serve(reader, writer):
        try:
            peer = writer.get_extra_info("socket")
            _, uid, _ = struct.unpack("3i", peer.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
            if uid != client_uid:
                raise PermissionError("unexpected native command client")
            async with asyncio.timeout(5):
                size, = struct.unpack("!I", await reader.readexactly(4))
                if size > MAX_REQUEST:
                    raise ValueError("native command request is too large")
                data = await reader.readexactly(size)
            code = await tool.run(data, reader, writer)
        except (OSError, ValueError, DockerError, OwnershipError, asyncio.IncompleteReadError, TimeoutError) as exc:
            code = 125
            msg = ("native command: " + str(exc)[:400] + "\n").encode()
            writer.write(HEADER.pack(b"E", len(msg)) + msg)
        finally:
            try:
                if not writer.is_closing() and "code" in locals():
                    writer.write(HEADER.pack(b"X", 1) + bytes([code]))
                    await writer.drain()
            except OSError:
                pass
            writer.close()

    def connected(reader, writer):
        if not accepting:
            writer.close()
            return
        task = asyncio.create_task(serve(reader, writer))
        active.add(task)
        def finished(done):
            active.discard(done)
            if not done.cancelled():
                done.exception()
        task.add_done_callback(finished)

    path = Path(logs_dir) / Path(ENDPOINT).name
    directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    bound = False
    try:
        # Host trial paths can exceed Linux's Unix socket address length.
        sock.bind(f"/proc/self/fd/{directory}/{path.name}")
        bound = True
        # Peer credentials select the task UID even when it differs from the
        # supervisor. Only the agent's private log mount exposes this socket.
        os.chmod(path, 0o600 if client_uid in (0, os.getuid()) else 0o666)
        server = await asyncio.start_unix_server(connected, sock=sock)
        primary = None
        try:
            yield
        except BaseException as exc:
            primary = str(exc) if isinstance(exc, ToolCleanupError) else type(exc).__name__
            raise
        finally:
            accepting = False
            server.close()
            await server.wait_closed()
            for task in list(active):
                task.cancel()
            await asyncio.gather(*list(active), return_exceptions=True)
            if tool.recovery:
                await asyncio.gather(asyncio.shield(tool.recovery), return_exceptions=True)
            if tool.failed:
                raise ToolCleanupError(primary or "NativeCommandError")
    finally:
        sock.close()
        if bound:
            path.unlink(missing_ok=True)
        os.close(directory)
