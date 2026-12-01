import importlib.util
import pathlib
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('ai_package', pathlib.Path(__file__).parents[1] / 'package.py')
p = importlib.util.module_from_spec(spec)
spec.loader.exec_module(p)

class AIRunnerPackageTests(unittest.TestCase):
    def test_ai_package_runner_and_assets(self):
        root = pathlib.Path(__file__).parents[3]
        self.assertTrue((root / 'internal/bridge/ui/assets/ai-view.js').is_file())
        with mock.patch.object(p, 'run', return_value='Usage:\n drivebridge feishu _ai_runner [flags]\n') as run:
            p.check_ai_runner('drivebridge')
            run.assert_called_once_with(['drivebridge', 'feishu', '_ai_runner', '--help'])
        with mock.patch.object(p, 'run', return_value='Usage:\n drivebridge [command]\n'):
            with self.assertRaisesRegex(ValueError, 'AI runner'):
                p.check_ai_runner('drivebridge')
