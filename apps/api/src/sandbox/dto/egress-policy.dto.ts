/*
 * Copyright 2025 Daytona Platforms Inc.
 * Copyright Cognifyi
 * SPDX-License-Identifier: AGPL-3.0
 */

import {
  ArrayMaxSize,
  IsArray,
  IsEnum,
  IsInt,
  IsNotEmpty,
  IsOptional,
  IsString,
  Max,
  MaxLength,
  Min,
  Validate,
  ValidateNested,
  ValidationArguments,
  ValidatorConstraint,
  ValidatorConstraintInterface,
} from 'class-validator'
import { Type } from 'class-transformer'
import { ApiProperty, ApiPropertyOptional, ApiSchema } from '@nestjs/swagger'

export enum EgressPolicyMode {
  DENY = 'deny',
  ALLOWLIST = 'allowlist',
  ALLOW_ALL = 'allow_all',
}

export enum EgressRuleKind {
  DOMAIN = 'domain',
  DOMAIN_SUFFIX = 'domain_suffix',
  CIDR = 'cidr',
}

// Matches the runner limits: one iptables multiport match per rule, and only
// TCP 80/443 can be proxied for a domain rule.
export const MAX_EGRESS_RULES = 16
export const MAX_EGRESS_PORTS_PER_RULE = 15

const HOST_LABEL = /^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/

// Strict so the API accepts exactly what net.ParseCIDR does: no empty prefix,
// no sign/float/hex prefixes, and no leading-zero octets (Go rejects those).
const IPV4_CIDR = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\/(0|[1-9]\d?)$/

function isValidIPv4Cidr(value: string): boolean {
  const match = IPV4_CIDR.exec(value)
  if (!match) {
    return false
  }
  if (Number(match[5]) > 32) {
    return false
  }
  for (let i = 1; i <= 4; i++) {
    const octet = match[i]
    if (octet.length > 1 && octet.startsWith('0')) {
      return false
    }
    if (Number(octet) > 255) {
      return false
    }
  }
  return true
}

function isValidHostname(value: string): boolean {
  const host = value.endsWith('.') ? value.slice(0, -1) : value
  if (host.length === 0 || host.length > 253) {
    return false
  }
  return host.split('.').every((label) => HOST_LABEL.test(label))
}

export function egressRuleError(rule: Partial<EgressPolicyRuleDto>): string | undefined {
  const pattern = rule.pattern
  if (!pattern) {
    return undefined
  }
  if (rule.kind === EgressRuleKind.CIDR) {
    return isValidIPv4Cidr(pattern) ? undefined : `'${pattern}' is not an IPv4 CIDR`
  }
  if (rule.kind !== EgressRuleKind.DOMAIN && rule.kind !== EgressRuleKind.DOMAIN_SUFFIX) {
    return undefined
  }
  const host = pattern.startsWith('*.') ? pattern.slice(2) : pattern
  if (!isValidHostname(host)) {
    return `'${pattern}' is not a valid domain`
  }
  const unsupported = (rule.ports ?? []).filter((port) => port !== 80 && port !== 443)
  if (unsupported.length > 0) {
    return `domain rules support ports 80 and 443 only (got ${unsupported.join(', ')})`
  }
  return undefined
}

@ValidatorConstraint({ name: 'egressRule', async: false })
class EgressRuleConstraint implements ValidatorConstraintInterface {
  validate(_value: unknown, args: ValidationArguments): boolean {
    return egressRuleError(args.object as Partial<EgressPolicyRuleDto>) === undefined
  }

  defaultMessage(args: ValidationArguments): string {
    return egressRuleError(args.object as Partial<EgressPolicyRuleDto>) ?? 'invalid egress rule'
  }
}

@ApiSchema({ name: 'EgressPolicyRule' })
export class EgressPolicyRuleDto {
  @ApiProperty({
    description: 'The kind of egress rule',
    enum: EgressRuleKind,
    enumName: 'EgressRuleKind',
    example: EgressRuleKind.DOMAIN,
  })
  @IsEnum(EgressRuleKind)
  kind: EgressRuleKind

  @ApiProperty({
    description: 'The domain, domain suffix or IPv4 CIDR the rule applies to',
    example: 'example.com',
  })
  @IsString()
  @IsNotEmpty()
  @MaxLength(253)
  // Kind-dependent checks (IPv4 CIDR, hostname shape, domain ports) mirror the
  // runner: a policy it rejects after the fact would stay stored and break
  // every later start/recover for the sandbox.
  @Validate(EgressRuleConstraint)
  pattern: string

  @ApiPropertyOptional({
    description: 'Ports the rule applies to. Empty or omitted means any port. Domain rules accept 80 and 443 only.',
    type: [Number],
    example: [443],
  })
  @IsOptional()
  @IsArray()
  @ArrayMaxSize(MAX_EGRESS_PORTS_PER_RULE)
  @IsInt({ each: true })
  @Min(1, { each: true })
  @Max(65535, { each: true })
  ports?: number[]
}

@ApiSchema({ name: 'EgressPolicy' })
export class EgressPolicyDto {
  @ApiProperty({
    description: 'The egress policy mode',
    enum: EgressPolicyMode,
    enumName: 'EgressPolicyMode',
    example: EgressPolicyMode.ALLOWLIST,
  })
  @IsEnum(EgressPolicyMode)
  mode: EgressPolicyMode

  @ApiPropertyOptional({
    description: 'The egress rules applied by the policy. Unused by deny and allow_all.',
    type: [EgressPolicyRuleDto],
  })
  @IsOptional()
  @IsArray()
  @ArrayMaxSize(MAX_EGRESS_RULES)
  @ValidateNested({ each: true })
  @Type(() => EgressPolicyRuleDto)
  rules?: EgressPolicyRuleDto[]
}
