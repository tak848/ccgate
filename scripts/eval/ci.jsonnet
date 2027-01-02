// The eval workflow signs in with the profile that it writes. See
// .github/workflows/eval.yml.
{
  provider: {
    name: 'anthropic',
    model: 'claude-haiku-5-5',
    auth: { type: 'profile', profile: 'eval' },
  },
}
