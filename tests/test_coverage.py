"""Check optional Coverage settings in the project templates and examples."""

import re
import tempfile
import unittest
from itertools import product
from pathlib import Path

import yaml

SKILL = Path(__file__).resolve().parents[1] / "skills/mdf"
SETS = ("ci_smoke", "release")
METRICS = ("line", "branch")


def examples(name):
    text = (SKILL / f"references/{name}.md").read_text(encoding="utf-8")
    repo, modules = re.findall(r"^```yaml\n(.*?)^```$", text, re.M | re.S)
    return yaml.safe_load(repo), yaml.safe_load(modules)


def errors(entry, prefix=""):
    coverage = entry.get("coverage", {})
    key = prefix + "coverage"
    if not isinstance(coverage, dict):
        return [key]
    problems = []
    for name in SETS:
        settings = coverage.get(name, {})
        if not isinstance(settings, dict):
            problems.append(f"{key}.{name}")
            continue
        for metric in METRICS:
            if metric in settings:
                value = settings[metric]
                if type(value) not in (int, float) or not 0 <= value <= 100:
                    problems.append(f"{key}.{name}.{metric}")
    return problems


class Coverage(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.directory = Path(tmp.name) / ".mdf"
        self.directory.mkdir()
        templates = SKILL / "assets/templates"
        self.repo = yaml.safe_load((templates / "config.yaml").read_bytes())
        self.modules = yaml.safe_load((templates / "modules.yaml").read_bytes())

    def check_files(self, repo, modules, expected=None):
        def read_back(name, data):
            path = self.directory / name
            path.write_text(yaml.safe_dump(data), encoding="utf-8")
            return yaml.safe_load(path.read_bytes())

        problems = errors(read_back("config.yaml", repo))
        for name, entry in read_back("modules.yaml", modules)["modules"].items():
            problems.extend(errors(entry, f"modules.{name}."))
        self.assertEqual(problems, expected or [])

    def check_both_levels(self, settings, problem=None):
        entry = {"paths": ["api"], "coverage": settings}
        with self.subTest(level="Repo", settings=settings):
            self.check_files(self.repo | {"coverage": settings}, self.modules, [problem] if problem else [])
        with self.subTest(level="Module", settings=settings):
            expected = [f"modules.api.{problem}"] if problem else []
            self.check_files(self.repo, {"modules": {"api": entry}}, expected)

    def check_without_settings(self, repo, modules):
        self.assertNotIn("coverage", repo)
        for entry in modules["modules"].values():
            self.assertNotIn("coverage", entry)
        self.check_files(repo, modules)

    def test_templates(self):
        self.check_without_settings(self.repo, self.modules)

    def test_existing_examples(self):
        for name in ("project", "verification"):
            with self.subTest(reference=name):
                self.check_without_settings(*examples(name))

    def test_repo_example(self):
        repo, _ = examples("coverage")
        self.assertEqual(repo["capabilities"].keys(), {"build", "lint", "quick", "smoke", "release"})
        settings = repo["coverage"]
        for name in SETS:
            self.assertTrue(settings[name].keys() & set(METRICS))
        self.assertNotEqual(settings["ci_smoke"], settings["release"])
        self.check_files(repo, self.modules)

    def test_module_example(self):
        repo, modules = examples("coverage")
        entries = list(modules["modules"].values())
        for entry in entries:
            self.assertTrue(entry["paths"])
        self.assertTrue(any(e.get("coverage") and "capabilities" not in e for e in entries))
        self.assertTrue(any("coverage" not in e for e in entries))
        sets = [s for e in [repo, *entries] for s in e.get("coverage", {}).values()]
        for metric in METRICS:
            self.assertTrue(any(metric in s for s in sets))
        self.assertTrue(any(isinstance(v, float) for s in sets for v in s.values()))
        self.check_files(repo, modules)

    def test_optional_keys_and_boundaries(self):
        self.check_both_levels({})
        for name in SETS:
            self.check_both_levels({name: {}})
            for metric, value in product(METRICS, (0, 100, 85.5)):
                self.check_both_levels({name: {metric: value}})

    def test_module_only_with_repo_placeholder(self):
        self.assertIn("missing", self.repo["capabilities"]["release"])
        _, modules = examples("coverage")
        self.assertTrue(modules["modules"]["api"]["coverage"]["release"])
        self.check_files(self.repo, modules)

    def test_unknown_keys(self):
        settings = {"custom": None, "release": {"custom": "value", "line": 75}}
        self.check_both_levels(settings)
        self.check_files(self.repo | {"custom": True}, {"modules": {"api": {"paths": ["api"], "custom": []}}})

    def test_invalid_mappings(self):
        for value in (None, 80, []):
            self.check_both_levels(value, "coverage")
            for name in SETS:
                self.check_both_levels({name: value}, f"coverage.{name}")

    def test_invalid_percentages(self):
        values = (-1, 100.1, "80", "80%", True, False, None, float("nan"), float("inf"), float("-inf"))
        for name, metric, value in product(SETS, METRICS, values):
            self.check_both_levels({name: {metric: value}}, f"coverage.{name}.{metric}")

    def test_report_only_invalid_metric(self):
        self.check_both_levels({"release": {"line": 85, "branch": 120}}, "coverage.release.branch")


if __name__ == "__main__":
    unittest.main(verbosity=2)
