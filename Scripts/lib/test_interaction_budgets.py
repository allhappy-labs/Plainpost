"""Tests for interaction_budgets.py: python3 -I -m unittest discover -s Scripts/lib -p 'test_interaction_budgets.py'."""

import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import interaction_budgets  # noqa: E402

LOG = """\
2026-11-19 10:00:00.000 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction ActionFeedback ms=12.50 outcome=shown action=archive
2026-11-19 10:00:00.100 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction ActionFeedback ms=180.00 outcome=shown action=archive
2026-11-19 10:00:00.200 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction UndoFeedback ms=40.00 outcome=shown action=archive rows=1
2026-11-19 10:00:00.300 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction SearchResults ms=3.00 outcome=superseded
2026-11-19 10:00:00.400 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction SearchResults ms=290.00 outcome=shown rows=20
2026-11-19 10:00:00.500 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction LoadMorePage ms=30.00 outcome=shown page=2 rows=400
2026-11-19 10:00:00.600 I  Plainpost[1:2] [com.plainpost.performance:interaction] interaction ScrollStep ms=4.00 outcome=shown step=0
unrelated line
"""


class InteractionBudgetsTests(unittest.TestCase):
    def test_parses_only_interaction_lines(self):
        samples = interaction_budgets.parse(LOG.splitlines())
        self.assertEqual(len(samples), 7)
        self.assertEqual(samples[0].name, "ActionFeedback")
        self.assertEqual(samples[0].ms, 12.5)
        self.assertEqual(samples[3].outcome, "superseded")

    def test_reports_p95_against_the_owner_numbers(self):
        lines = interaction_budgets.report(interaction_budgets.parse(LOG.splitlines()), "mac")
        by_label = {line.split("  ")[1].strip(): line for line in lines[2:] if line.startswith("  ") and not line.startswith("  load")}
        self.assertIn("FAIL", by_label["archive → row gone"])
        self.assertIn("PASS", by_label["undo → row back"])
        self.assertIn("FAIL", by_label["typing → results"])
        self.assertIn("1 superseded or timed out", by_label["typing → results"])
        self.assertIn("PASS", by_label["scroll step (p95)"])
        self.assertIn("no samples", by_label["conversation open"])
        self.assertIn("not instrumented yet", by_label["remote change → row patched"])
        self.assertIn("load more by page (ms): 2: 30.0", lines[-1])

    def test_percentile_takes_the_upper_rank(self):
        self.assertEqual(interaction_budgets.percentile([1, 2, 3, 4], 0.95), 4)
        self.assertEqual(interaction_budgets.percentile(list(range(1, 101)), 0.95), 96)


if __name__ == "__main__":
    unittest.main()
