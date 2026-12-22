// Conventional Commits, scoped by service. See docs/spec.md#conventions.
export default {
  extends: ['@commitlint/config-conventional'],
  // Dependabot's bodies link release notes on lines over 100 characters; its commits carry
  // this trailer and are skipped (ADR 0012). Every other commit is linted in full.
  ignores: [(message) => /^Signed-off-by: dependabot\[bot\] <support@github\.com>$/m.test(message)],
  rules: {
    'type-enum': [2, 'always', ['feat', 'fix', 'perf', 'refactor', 'test', 'docs', 'build', 'ci', 'chore', 'infra', 'revert']],
    'scope-enum': [2, 'always', ['gateway', 'auth', 'sidecar', 'catalog', 'inventory', 'promotions', 'reporting', 'orders', 'payments', 'notifier', 'contracts', 'e2e', 'load', 'terraform', 'compose', 'adr', 'repo']],
    'scope-empty': [1, 'never'],
    'subject-case': [2, 'never', ['upper-case', 'pascal-case', 'start-case']],
    'header-max-length': [2, 'always', 72],
  },
};
