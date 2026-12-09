/*
 * Copyright Cognifyi
 * SPDX-License-Identifier: AGPL-3.0
 */

import { plainToInstance } from 'class-transformer'
import { validate } from 'class-validator'
import { EgressPolicyDto, EgressPolicyMode, EgressRuleKind } from './egress-policy.dto'

function validatePolicy(policy: unknown) {
  return validate(plainToInstance(EgressPolicyDto, policy))
}

function rule(kind: EgressRuleKind, pattern: string, ports?: number[]) {
  return { kind, pattern, ...(ports ? { ports } : {}) }
}

describe('EgressPolicyDto', () => {
  it('accepts a mixed allowlist', async () => {
    const errors = await validatePolicy({
      mode: EgressPolicyMode.ALLOWLIST,
      rules: [
        rule(EgressRuleKind.DOMAIN, 'example.com', [443]),
        rule(EgressRuleKind.DOMAIN_SUFFIX, 'api.example.com', [80, 443]),
        rule(EgressRuleKind.CIDR, '10.0.0.0/8'),
        rule(EgressRuleKind.CIDR, '1.2.3.4/32', [5432]),
      ],
    })

    expect(errors).toHaveLength(0)
  })

  it.each([
    '1.2.3.4/',
    '1.2.3.4/+8',
    '1.2.3.4/8.0',
    '1.2.3.4/0x8',
    '010.0.0.0/8',
    '1.2.3.4/33',
    '1.2.3/8',
    '256.0.0.0/8',
  ])('rejects CIDR %s', async (pattern) => {
    const errors = await validatePolicy({
      mode: EgressPolicyMode.ALLOWLIST,
      rules: [rule(EgressRuleKind.CIDR, pattern)],
    })

    expect(errors.length).toBeGreaterThan(0)
  })

  it('rejects a domain rule with a non-HTTP port', async () => {
    const errors = await validatePolicy({
      mode: EgressPolicyMode.ALLOWLIST,
      rules: [rule(EgressRuleKind.DOMAIN, 'example.com', [8080])],
    })

    expect(errors.length).toBeGreaterThan(0)
  })

  it('rejects more than 16 rules', async () => {
    const rules = Array.from({ length: 17 }, (_, i) => rule(EgressRuleKind.DOMAIN, `host${i}.example.com`))
    const errors = await validatePolicy({ mode: EgressPolicyMode.ALLOWLIST, rules })

    expect(errors.length).toBeGreaterThan(0)
  })

  it('rejects more than 15 ports on one rule', async () => {
    const ports = Array.from({ length: 16 }, (_, i) => 1000 + i)
    const errors = await validatePolicy({
      mode: EgressPolicyMode.ALLOWLIST,
      rules: [rule(EgressRuleKind.CIDR, '10.0.0.0/8', ports)],
    })

    expect(errors.length).toBeGreaterThan(0)
  })
})
