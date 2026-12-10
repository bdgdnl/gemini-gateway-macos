#!/usr/bin/env python3
"""Run the shared, loopback-only Gateway scenarios against the Windows port."""

import os
import pathlib
import sys
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
os.environ.setdefault("GATEWAY_TEST_BIN", str(ROOT / "dist/windows-x64/GeminiGateway.exe"))

from integration import Integration


MAC_ONLY = {
    "test_amnezia_status_rejects_other_vpns_and_disconnected_tunnels",
    "test_client_launch_removes_electron_node_environment",
    "test_client_that_exits_immediately_is_not_reported_as_started",
}

if __name__ == "__main__":
    names = unittest.defaultTestLoader.getTestCaseNames(Integration)
    suite = unittest.TestSuite(Integration(name) for name in names if name not in MAC_ONLY)
    sys.exit(not unittest.TextTestRunner(verbosity=2).run(suite).wasSuccessful())
