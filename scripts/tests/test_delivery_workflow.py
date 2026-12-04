import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]


class DeliveryWorkflowTests(unittest.TestCase):
    def test_publish_is_explicit_and_pulls_no_pr_credentials(self):
        workflow = (ROOT / '.github/workflows/docker-publish.yml').read_text()
        triggers = workflow.split('\non:\n', 1)[1].split('\n\n', 1)[0]
        self.assertIn('workflow_dispatch:', triggers)
        self.assertNotRegex(triggers, r'(?m)^  (push|pull_request):')
        self.assertIn('github.event.inputs', workflow)
        self.assertIn('cancel-in-progress: false', workflow)

    def test_ci_and_publish_share_the_image_acceptance_step(self):
        workflow = (ROOT / '.github/workflows/docker-publish.yml').read_text()
        go = (ROOT / '.github/workflows/go-ci.yml').read_text()
        self.assertIn('scripts/check_candidate_image.sh', workflow)
        self.assertIn('scripts/check_candidate_image.sh', go)
        self.assertNotIn('packages: write', go)
        self.assertLess(workflow.index('scripts/check_candidate_image.sh'), workflow.index('docker push'))
        self.assertNotRegex(workflow, r'(?m)^\s*.*:latest\b')

    def test_build_uses_fresh_locked_web_assets(self):
        dockerfile = (ROOT / 'Dockerfile').read_text()
        self.assertIn('pnpm install --frozen-lockfile', dockerfile)
        self.assertRegex(dockerfile, r'(?m)^RUN .*(?:&& )?pnpm (?:run )?build$')
        self.assertRegex(dockerfile, r'COPY --from=[\w-]+ .*?/assets/dist .*?/assets/dist')
        self.assertNotRegex(dockerfile, r'(?m)^COPY \. \.\s*$')
        self.assertIn('internal/monitor/assets/dist', (ROOT / '.dockerignore').read_text().splitlines())

    def test_go_check_name_is_stable_and_old_runs_can_be_cancelled(self):
        go = (ROOT / '.github/workflows/go-ci.yml').read_text()
        self.assertIn('name: Go checks', go)
        self.assertRegex(go, r'(?m)^    branches: \[main\]$')
        self.assertIn('cancel-in-progress:', go)


if __name__ == '__main__':
    unittest.main()
