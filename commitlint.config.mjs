// Conventional Commits, scoped by service. See docs/spec.md#conventions.
export default {
  extends: ['@commitlint/config-conventional'],
  rules: {
    'type-enum': [2, 'always', ['feat', 'fix', 'perf', 'refactor', 'test', 'docs', 'build', 'ci', 'chore', 'infra', 'revert']],
    'scope-enum': [2, 'always', ['gateway', 'auth', 'sidecar', 'catalog', 'inventory', 'orders', 'payments', 'notifier', 'contracts', 'e2e', 'load', 'terraform', 'compose', 'adr', 'repo']],
    'scope-empty': [1, 'never'],
    'subject-case': [2, 'never', ['upper-case', 'pascal-case', 'start-case']],
    'header-max-length': [2, 'always', 72],
  },
};
