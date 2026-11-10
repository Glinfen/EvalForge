"""Standalone SWE-rebench log parsers used by the Harbor verifier.

The parser behavior in this file mirrors the corresponding implementations in
``swan.evaluation.parsers``.  It deliberately has no third-party dependencies,
because it runs inside benchmark images with only their system Python.
"""

from __future__ import annotations

import contextlib
import fnmatch
import json
import re
import xml.etree.ElementTree as ET

PASSED = "PASSED"
FAILED = "FAILED"
SKIPPED = "SKIPPED"
ERROR = "ERROR"

ParsedTestLog = dict[str, str]

ANSI_ESCAPE_RE = re.compile(r"\x1B(?:[@-Z\\-_]|\[[0-?]*[ -/]*[@-~]|[()][A-Z0-9])")


def ansi_escape(text: str) -> str:
    return ANSI_ESCAPE_RE.sub("", text)


# Go -------------------------------------------------------------------------

GO_TEST_RE = re.compile(r"^--- (PASS|FAIL|SKIP): (.+) \((.+)\)$")
GO_TEST_STATUSES = {"PASS": PASSED, "FAIL": FAILED, "SKIP": SKIPPED}
GO_JSON_STATUSES = {"pass": PASSED, "fail": FAILED, "skip": SKIPPED}


def _parse_go_json_event(event: dict[str, object]) -> tuple[str, str] | None:
    action = event.get("Action")
    test_name = event.get("Test")
    if isinstance(test_name, str) and test_name:
        package = event.get("Package")
        if isinstance(package, str) and package:
            test_name = f"{package}::{test_name}"
        status = GO_JSON_STATUSES.get(action) if isinstance(action, str) else None
        return (test_name, status) if status is not None else None

    package = event.get("Package")
    failed_build = event.get("FailedBuild")
    if (
        action == "fail"
        and isinstance(package, str)
        and package.strip()
        and isinstance(failed_build, str)
        and failed_build.strip()
    ):
        return f"{package.strip()}::<build>", ERROR
    return None


def parse_log_gotest(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    for line in log.split("\n"):
        stripped = line.strip()
        if match := GO_TEST_RE.match(stripped):
            status, test_name, _duration = match.groups()
            results[test_name] = GO_TEST_STATUSES[status]
            continue
        if not stripped.startswith("{"):
            continue
        try:
            event = json.loads(stripped)
        except json.JSONDecodeError:
            continue
        if parsed := _parse_go_json_event(event):
            test_name, status = parsed
            results[test_name] = status
    return results


# Cargo ----------------------------------------------------------------------

CARGO_ANSI_RE = re.compile(r"\x1b\[[0-9;]*m")
CARGO_TEST_RE = re.compile(r"^test\s+(.+?)\s+\.\.\.\s*(.*)$")
NEXTEST_RE = re.compile(r"^\s*(PASS|FAIL)\s+\[[^\]]+\]\s+\S+\s+(.+?)\s*$")
CARGO_BUILD_FAILURE_RE = re.compile(
    r"^error: could not compile `(?P<crate>[^`]+)`"
    r"(?: \([^)]+\))? due to (?:\d+ )?previous errors?"
    r"(?:; \d+ warnings? emitted)?$"
)


def _cargo_outcome(output: str) -> str | None:
    output = output.strip()
    if output.startswith("ok") or output.endswith(" ok"):
        return PASSED
    if output.startswith("FAILED") or output.endswith(" FAILED"):
        return FAILED
    return None


def _pending_outcome(line: str) -> str | None:
    if line.startswith("ok"):
        return PASSED
    failed_suffix = line[len("FAILED") : len("FAILED") + 1]
    if line == "FAILED" or (line.startswith("FAILED") and not failed_suffix.isalnum()):
        return FAILED
    return None


def _parse_cargo_tests(
    line: str,
    results: ParsedTestLog,
    pending_test_names: list[str],
) -> bool:
    found_cargo_test = False
    start_index = 0
    while True:
        test_marker_index = line.find("test ", start_index)
        if test_marker_index < 0:
            return found_cargo_test
        match = CARGO_TEST_RE.match(line[test_marker_index:])
        if match:
            found_cargo_test = True
            test_name, output = match.groups()
            if "test " in test_name:
                test_name = test_name.rsplit("test ", 1)[1]
            if outcome := _cargo_outcome(output):
                results[test_name] = outcome
            else:
                pending_test_names.append(test_name)
        start_index = test_marker_index + len("test ")


def parse_log_cargo(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    pending_test_names: list[str] = []
    for raw_line in log.split("\n"):
        line = CARGO_ANSI_RE.sub("", raw_line).strip()
        if build_failure := CARGO_BUILD_FAILURE_RE.match(line):
            results[f"{build_failure.group('crate')}::<build>"] = ERROR
            continue
        pending_outcome = _pending_outcome(line)
        if pending_outcome is not None and pending_test_names:
            results[pending_test_names.pop()] = pending_outcome
            continue
        if _parse_cargo_tests(line, results, pending_test_names):
            continue
        if match := NEXTEST_RE.match(line):
            outcome, test_name = match.groups()
            results[test_name] = PASSED if outcome == "PASS" else FAILED
    return results


# Pytest ---------------------------------------------------------------------

PYTEST_STATUSES = (FAILED, PASSED, SKIPPED, ERROR)


def _parse_pytest_status_line(line: str) -> tuple[str, str] | None:
    line = line.strip()
    if not line:
        return None
    for status in PYTEST_STATUSES:
        if line.startswith(status):
            normalized = line.replace(" - ", " ") if status == FAILED else line
            test_case = normalized.split()
            if len(test_case) > 1:
                return test_case[1], status
        match = re.match(
            rf"^(?P<test>\S+::\S.*?)\s+{re.escape(status)}(?:\s|$)",
            line,
        )
        if match:
            return match.group("test"), status
    return None


def _pytest_node_id(classname: str, name: str) -> str | None:
    parts = classname.split(".")
    module_indexes = [
        index
        for index, part in enumerate(parts)
        if part.startswith("test_") or part.endswith("_test")
    ]
    if not module_indexes:
        return None
    module_index = module_indexes[-1]
    module = "/".join(parts[: module_index + 1]) + ".py"
    return "::".join([module, *parts[module_index + 1 :], name])


def _parse_appended_junit(log: str) -> ParsedTestLog | None:
    start = log.rfind("<testsuites")
    closing = "</testsuites>"
    end = log.find(closing, start)
    if start < 0 or end < 0:
        return None
    try:
        root = ET.fromstring(log[start : end + len(closing)])
    except ET.ParseError:
        return None

    parsed: ParsedTestLog = {}
    for testcase in root.iter("testcase"):
        classname = testcase.get("classname")
        name = testcase.get("name")
        if not classname or not name:
            return None
        node_id = _pytest_node_id(classname, name)
        if node_id is None:
            return None
        if testcase.find("failure") is not None:
            status = FAILED
        elif testcase.find("error") is not None:
            status = ERROR
        elif testcase.find("skipped") is not None:
            status = SKIPPED
        else:
            status = PASSED
        parsed[node_id] = status
    return parsed or None


def parse_log_pytest(log: str) -> ParsedTestLog:
    if junit_results := _parse_appended_junit(log):
        return junit_results
    results: ParsedTestLog = {}
    for line in log.split("\n"):
        if parsed := _parse_pytest_status_line(line):
            test_name, status = parsed
            results[test_name] = status
    return results


# JavaScript -----------------------------------------------------------------

JS_DURATION_SUFFIX_RE = re.compile(
    r"(?:\s+\d+(?:\.\d+)?\s*(?:ms|s)|\s*\(\s*\d+(?:\.\d+)?\s*(?:ms|s)\s*\))\s*$",
    re.IGNORECASE,
)


def _strip_js_duration_suffix(name: str) -> str:
    return JS_DURATION_SUFFIX_RE.sub("", name).strip()


def _normalize_js_test_name(test_name: str) -> str:
    return re.sub(r"\s+", " ", _strip_js_duration_suffix(test_name)).strip()


def _is_js_build_status_line(test_name: str) -> bool:
    return _normalize_js_test_name(test_name).lower() == "built in"


def _strip_js_4_tag(payload: str) -> str:
    payload = payload.strip()
    if payload.startswith("[") and "]:" in payload:
        payload = payload.split("]:", 1)[1].strip()
    if payload.startswith(":"):
        payload = payload[1:].strip()
    return payload


def _strip_js_4_skip_markers(candidate: str, skip_markers: tuple[str, ...]) -> str:
    for marker in skip_markers:
        candidate = candidate.replace(marker, "")
    return candidate


def _record_js_4_result(
    results: ParsedTestLog,
    line: str,
    symbol: str,
    payload: str,
    pass_symbols: tuple[str, ...],
    fail_symbols: tuple[str, ...],
    skip_symbols: tuple[str, ...],
    skip_markers: tuple[str, ...],
) -> None:
    if symbol in pass_symbols:
        name = _strip_js_duration_suffix(_strip_js_4_tag(payload).strip())
        if name:
            results.setdefault(name, PASSED)
        return
    if symbol in fail_symbols:
        name = _strip_js_duration_suffix(_strip_js_4_tag(payload).strip())
        if name:
            results[name] = FAILED
        return
    if symbol in skip_symbols:
        candidate = _strip_js_4_skip_markers(_strip_js_4_tag(payload), skip_markers)
        name = _strip_js_duration_suffix(candidate.strip())
        if name:
            results[name] = SKIPPED
        return
    if any(marker in line.lower() for marker in skip_markers):
        candidate = _strip_js_4_skip_markers(line, skip_markers)
        name = _strip_js_duration_suffix(candidate.strip())
        if name:
            results[name] = SKIPPED


def parse_log_js_4(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    pass_symbols = ("✔", "✓")
    fail_symbols = ("✘", "✖", "×")
    skip_symbols = ("○", "◌", "◦", "⚪")
    skip_markers = ("(skipped)", "[skip]", "[skipped]", "[pending]", "[todo]")
    status_symbols = pass_symbols + fail_symbols + skip_symbols
    status_re = re.compile(
        r"(?:^|\s)([" + re.escape("".join(status_symbols)) + r"])(?:\s+)(.+)$"
    )
    for raw in log.splitlines():
        line = raw.strip()
        if not line:
            continue
        match = None
        for candidate in status_re.finditer(line):
            match = candidate
        symbol = match.group(1) if match else line[0]
        payload = match.group(2).strip() if match else line[1:].strip()
        _record_js_4_result(
            results,
            line,
            symbol,
            payload,
            pass_symbols,
            fail_symbols,
            skip_symbols,
            skip_markers,
        )
    return results


def parse_log_vitest(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    status_pattern = re.compile(
        r"^\s*(\u2713|\u00d7|\u2193)\s(.+?)(?:\s(\d+(?:\.\d+)?\s*m?s?|\[skipped\]))?$"
    )
    file_count_pattern = re.compile(r"^(.+?)\s+\(\d+\s+tests?(?:\s*\|[^)]*)?\)$")
    failed_file_pattern = re.compile(
        r"^\u276f\s+(.+?)\s+\(\d+\s+tests?\s*\|\s*\d+ failed\).*$"
    )
    failed_test_pattern = re.compile(r"^FAIL\s+(.+?)\s+>\s+(.+?)\s+>\s+(.+)$")
    prefixed_line_pattern = re.compile(r"^(?:[@\w./-]+(?::[@\w./-]+)*:\s+)(.+)$")

    for line in log.split("\n"):
        line = ansi_escape(line).strip()
        if prefix_match := prefixed_line_pattern.match(line):
            line = prefix_match.group(1).strip()
        if failed_file_match := failed_file_pattern.match(line):
            results[failed_file_match.group(1)] = FAILED
            continue
        if failed_test_match := failed_test_pattern.match(line):
            file_name, suite_name, test_name = failed_test_match.groups()
            results[f"{file_name} > {suite_name} > {test_name}"] = FAILED
            continue
        if match := status_pattern.match(line):
            status_symbol, test_name, _duration_or_skipped = match.groups()
            if _is_js_build_status_line(test_name):
                continue
            if file_count_match := file_count_pattern.match(test_name):
                test_name = file_count_match.group(1)
            test_name = _normalize_js_test_name(test_name)
            if status_symbol == "✓":
                results[test_name] = PASSED
            elif status_symbol == "\u00d7":
                results[test_name] = FAILED
            elif status_symbol == "\u2193":
                results[test_name] = SKIPPED
    return results


# Java -----------------------------------------------------------------------


def _parse_junit_testcases_from_text(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    open_tag_re = re.compile(r"<testcase\b([^>]*)>", re.DOTALL)
    attr_re = re.compile(r'(\w+)="([^"]*)"')
    pos = 0
    while match := open_tag_re.search(log, pos):
        raw_attrs = match.group(1) or ""
        attrs = dict(attr_re.findall(raw_attrs))
        name = attrs.get("name")
        classname = attrs.get("classname", "")
        if not name:
            pos = match.end()
            continue
        if raw_attrs.strip().endswith("/"):
            content = ""
            pos = match.end()
        else:
            close_pos = log.find("</testcase>", match.end())
            if close_pos != -1:
                content = log[match.end() : close_pos]
                pos = close_pos + len("</testcase>")
            else:
                content = log[match.end() : match.end() + 4096]
                pos = match.end()
        full_name = f"{classname} {name}".strip() if classname else name
        if "<failure" in content:
            status = FAILED
        elif "<error" in content:
            status = ERROR
        elif "<skipped" in content:
            status = SKIPPED
        else:
            status = PASSED
        results[full_name] = status
    return results


def parse_log_maven(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    current_test_name = "---NO TEST NAME FOUND YET---"
    test_name_pattern = r"^.*-Dtest=(\S+).*$"
    running_pattern = r"^\[INFO\]\s+Running\s+(\S+)$"
    result_pattern = r"^.*BUILD (SUCCESS|FAILURE)$"
    for line in log.split("\n"):
        if test_name_match := re.match(test_name_pattern, line.strip()):
            current_test_name = test_name_match.group(1)
            continue
        if running_match := re.match(running_pattern, line.strip()):
            current_test_name = running_match.group(1)
            continue
        if result_match := re.match(result_pattern, line.strip()):
            results[current_test_name] = (
                PASSED if result_match.group(1) == "SUCCESS" else FAILED
            )
    return results


def _mvn_failure_status(line: str) -> str:
    return ERROR if "Exception" in line and "AssertionError" not in line else FAILED


def _mvn_status_from_summary_counts(
    tests_run: int, failures: int, errors: int, skipped: int
) -> str:
    if failures == 0 and errors == 0:
        return PASSED if tests_run > skipped else SKIPPED
    return FAILED


def parse_java_mvn(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    failure_re = re.compile(
        r"^\[ERROR\]\s+(?P<class>[A-Za-z0-9_$.]+)\.(?P<method>[A-Za-z0-9_$.]+?)(?::(?P<line>\d+))?\b"
    )
    running_re = re.compile(r"^(?:\[INFO\]\s+)?Running\s+([A-Za-z0-9_$.]+)$")
    gradle_class_re = re.compile(r"^([A-Za-z0-9_$.]+(?:Test|Tests|IT|ITCase))$")
    gradle_test_status_re = re.compile(
        r"^Test\s+(.+?)\s+(PASSED|FAILED)(?:\s+\(\d+(?:\.\d+)?\s*m?s\))?$"
    )
    summary_re = re.compile(
        r"Tests run:\s*(\d+),\s*Failures:\s*(\d+),\s*Errors:\s*(\d+),"
        r"\s*Skipped:\s*(\d+)"
    )
    seen_running: set[str] = set()
    current_running: str | None = None
    current_gradle_class: str | None = None

    for raw in log.splitlines():
        line = raw.strip()
        if not line:
            continue
        if running_match := running_re.match(line):
            current_running = running_match.group(1)
            current_gradle_class = current_running
            seen_running.add(current_running)
            continue
        if class_match := gradle_class_re.match(line):
            current_gradle_class = class_match.group(1)
            seen_running.add(current_gradle_class)
            continue
        if test_match := gradle_test_status_re.match(line):
            if current_gradle_class:
                method, status_word = test_match.groups()
                status = PASSED if status_word == "PASSED" else FAILED
                results[f"{current_gradle_class} {method}"] = status
                if status == FAILED:
                    results[current_gradle_class] = status
                else:
                    results.setdefault(current_gradle_class, status)
            continue
        if failure_match := failure_re.match(line):
            clazz = failure_match.group("class")
            method = failure_match.group("method")
            results[f"{clazz}.{method}"] = _mvn_failure_status(line)
            results[clazz] = FAILED
            continue
        if summary_match := summary_re.search(line):
            tests_run, failures, errors, skipped = map(int, summary_match.groups())
            clazz = (
                line.rsplit(" in ", 1)[-1].strip().rstrip(".:;")
                if " in " in line
                else None
            )
            result_name = clazz or current_running
            if result_name:
                status = _mvn_status_from_summary_counts(
                    tests_run, failures, errors, skipped
                )
                if status == FAILED:
                    results[result_name] = status
                else:
                    results.setdefault(result_name, status)
            current_running = None

    for test_name, status in _parse_junit_testcases_from_text(log).items():
        results.setdefault(test_name, status)
    for test_name, status in parse_log_maven(log).items():
        results.setdefault(test_name, status)
    if not results and seen_running:
        for clazz in seen_running:
            results.setdefault(clazz, PASSED)
    return results


def parse_java_mvn_v2(log: str) -> ParsedTestLog:
    results: ParsedTestLog = {}
    line_re = re.compile(
        r"^\[INFO\]\s+(?P<name>.+?)\s+\.\.+\s+(?P<status>SUCCESS|FAILURE|SKIPPED)(?:\s|\[|$)"
    )
    summary_re = re.compile(
        r"Tests run:\s*(\d+),\s*Failures:\s*(\d+),\s*Errors:\s*(\d+),"
        r"\s*Skipped:\s*(\d+)"
    )
    for raw in log.splitlines():
        line = raw.strip()
        if not line:
            continue
        if match := line_re.match(line):
            status_word = match.group("status")
            status = {
                "SUCCESS": PASSED,
                "FAILURE": FAILED,
                "SKIPPED": SKIPPED,
            }.get(status_word, ERROR)
            results[match.group("name")] = status
            continue
        if summary_match := summary_re.search(line):
            tests_run, failures, errors, skipped = map(int, summary_match.groups())
            aggregate_status = PASSED
            if failures > 0:
                aggregate_status = FAILED
            elif errors > 0:
                aggregate_status = ERROR
            elif skipped == tests_run:
                aggregate_status = SKIPPED
            results.setdefault("__suite__", aggregate_status)
    return results


PARSERS = {
    "parse_log_gotest": parse_log_gotest,
    "parse_log_cargo": parse_log_cargo,
    "parse_log_pytest": parse_log_pytest,
    "parse_log_js_4": parse_log_js_4,
    "parse_log_vitest": parse_log_vitest,
    "parse_java_mvn": parse_java_mvn,
    "parse_java_mvn_v2": parse_java_mvn_v2,
}


# Swan's normalized_passed_subset comparison ---------------------------------

PLACEHOLDER_TEST_NAMES = {"---NO TEST NAME FOUND YET---"}
MAVEN_SELECTOR_PLACEHOLDER_RE = re.compile(
    r'^"(?:[A-Za-z_$][\w$]*(?:Test)?(?:,[A-Za-z_$][\w$]*(?:Test)?){2,}'
    r"|[\w.*$-]*\*Test)$"
)
BUILD_SUMMARY_PLACEHOLDER_RE = re.compile(r"^\d+ modules transformed\.$")
JAVA_CLASS_SELECTOR_RE = re.compile(
    r"^(?:[A-Za-z_$][\w$]*\.)*[A-Z_$][\w$]*(?:Test|Tests|IT|ITCase)$"
)
JAVA_CLASS_GLOB_SELECTOR_RE = re.compile(
    r"^(?:[A-Za-z_$][\w$]*\.)*[A-Z_$*][\w$*]*(?:Test|Tests|IT|ITCase)$"
)
TEST_NAME_NORMALIZERS = (
    (
        re.compile(
            r"(?:\s+\[\d+(?:\.\d+)?\s*ms\]"
            r"|\s+\(\d+(?:\.\d+)?\s*m?s\)"
            r"|\s+\(\d+(?:\.\d+)?\s*ms\s+and\s+\d+\s+assertions\)"
            r"|\s+\d+(?:\.\d+)?m?s)$"
        ),
        "",
    ),
    (re.compile(r"\$\$Lambda/0x[0-9a-fA-F]+"), "$$Lambda/0x<id>"),
    (re.compile(r"@[0-9a-fA-F]{4,}\b"), "@<id>"),
    (re.compile(r"0x[0-9a-fA-F]{7,}"), "0x<addr>"),
    (re.compile(r"&\{\[[0-9_ ]{9,}\]\}"), "&{[<addr>]}"),
    (re.compile(r"\b(127\.0\.0\.1|localhost|0\.0\.0\.0):\d+\b"), r"\1:<port>"),
    (
        re.compile(
            r"\b\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?"
            r"(?:Z(?:\[[^\]]+\])?|[+-]\d{2}:\d{2})?\b"
        ),
        "<timestamp>",
    ),
    (
        re.compile(
            r"\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun) "
            r"(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) "
            r"\d{2} \d{4} \d{2}:\d{2}:\d{2} GMT[+-]\d{4} \([^)]*\)"
        ),
        "<date>",
    ),
    (
        re.compile(
            r"(?<=\[)(?:\d{10}\.\d+|\d{2}-\d{2}-\d{4}|\d{2}:\d{2}:\d{2})(?=\]|-)"
        ),
        "<param>",
    ),
    (re.compile(r"\b(Compiled in )\d+(?:\.\d+)?s\b"), r"\1<duration>s"),
    (re.compile(r"^\d+(?:\.\d+)?%\s+passed$"), "<percent> passed"),
    (re.compile(r"/tmp/[^/\s,)]+"), "/tmp/<tmp>"),
)


def _strip_shell_quotes(value: str) -> str:
    value = value.strip()
    while len(value) >= 2 and value[0] == value[-1] and value[0] in {"'", '"'}:
        value = value[1:-1].strip()
    return value.strip("'\"").strip()


def _normalize_test_name_for_compare(value: str) -> str:
    with contextlib.suppress(UnicodeError):
        value = value.encode("latin1").decode("utf-8")
    value = _strip_shell_quotes(ansi_escape(value))
    for pattern, replacement in TEST_NAME_NORMALIZERS:
        value = pattern.sub(replacement, value)
    return _strip_shell_quotes(value)


def _is_java_class_selector(name: str) -> bool:
    return JAVA_CLASS_SELECTOR_RE.fullmatch(name) is not None


def _is_java_class_glob_selector(name: str) -> bool:
    return "*" in name and JAVA_CLASS_GLOB_SELECTOR_RE.fullmatch(name) is not None


def _is_placeholder_test_name(name: str) -> bool:
    if name in PLACEHOLDER_TEST_NAMES or BUILD_SUMMARY_PLACEHOLDER_RE.fullmatch(name):
        return True
    return MAVEN_SELECTOR_PLACEHOLDER_RE.fullmatch(
        name
    ) is not None and not _is_java_class_glob_selector(name)


def _normalized_passed_names(names: set[str]) -> set[str]:
    normalized = {_normalize_test_name_for_compare(name) for name in names}
    return {name for name in normalized if name and not _is_placeholder_test_name(name)}


def _split_java_class_selectors(name: str) -> list[str] | None:
    if "," not in name or "(" in name or any(char.isspace() for char in name):
        return None
    parts = [part.strip() for part in name.split(",") if part.strip()]
    if len(parts) < 2 or not all(
        _is_java_class_selector(part) or _is_java_class_glob_selector(part)
        for part in parts
    ):
        return None
    return parts


def _java_class_aliases(class_name: str) -> set[str]:
    return {class_name, class_name.rsplit(".", 1)[-1]}


def _actual_passed_aliases(names: set[str]) -> set[str]:
    aliases: set[str] = set()
    for name in names:
        aliases.add(name)
        if _is_java_class_selector(name):
            aliases.update(_java_class_aliases(name))
        if " " in name:
            class_name, method_name = name.split(None, 1)
            if _is_java_class_selector(class_name):
                simple_class = class_name.rsplit(".", 1)[-1]
                aliases.add(f"{simple_class} {method_name}")
    return aliases


def _java_method_selector_aliases(name: str) -> set[str]:
    if "#" not in name:
        return set()
    class_name, method_name = name.split("#", 1)
    method_name = method_name.rstrip("()")
    aliases = {f"{class_name} {method_name}", f"{class_name} {method_name}()"}
    if _is_java_class_selector(class_name):
        simple_class = class_name.rsplit(".", 1)[-1]
        aliases.update(
            {f"{simple_class} {method_name}", f"{simple_class} {method_name}()"}
        )
    return aliases


def _expected_selector_satisfied(actual_passed: set[str], expected_name: str) -> bool:
    if _is_java_class_glob_selector(expected_name):
        return any(fnmatch.fnmatchcase(name, expected_name) for name in actual_passed)
    aliases = {expected_name}
    aliases.update(_java_method_selector_aliases(expected_name))
    if _is_java_class_selector(expected_name):
        aliases.update(_java_class_aliases(expected_name))
    return not aliases.isdisjoint(actual_passed)


def expected_name_satisfied(actual_passed: set[str], expected_name: str) -> bool:
    normalized_actual = _actual_passed_aliases(_normalized_passed_names(actual_passed))
    normalized_expected = _normalize_test_name_for_compare(expected_name)
    selectors = _split_java_class_selectors(normalized_expected) or [
        normalized_expected
    ]
    return all(
        _expected_selector_satisfied(normalized_actual, selector)
        for selector in selectors
    )


def normalized_passed_subset(
    actual_results: ParsedTestLog, expected_passed: set[str]
) -> bool:
    actual_passed = {
        name for name, status in actual_results.items() if status == PASSED
    }
    normalized_expected = _normalized_passed_names(expected_passed)
    return bool(normalized_expected) and all(
        expected_name_satisfied(actual_passed, expected_name)
        for expected_name in normalized_expected
    )
