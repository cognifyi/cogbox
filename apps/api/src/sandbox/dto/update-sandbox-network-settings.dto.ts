/*
 * Copyright 2025 Daytona Platforms Inc.
 * Copyright Cognifyi
 * SPDX-License-Identifier: AGPL-3.0
 */

import { IsString, IsBoolean, ValidateIf, ValidateNested } from 'class-validator'
import { Type } from 'class-transformer'
import { ApiPropertyOptional, ApiSchema } from '@nestjs/swagger'
import { EgressPolicyDto } from './egress-policy.dto'

@ApiSchema({ name: 'UpdateSandboxNetworkSettings' })
export class UpdateSandboxNetworkSettingsDto {
  @ApiPropertyOptional({
    description: 'Whether to block all network access for the sandbox',
    example: false,
  })
  @ValidateIf((_, value) => value !== undefined)
  @IsBoolean()
  networkBlockAll?: boolean

  @ApiPropertyOptional({
    description: 'Comma-separated list of allowed CIDR network addresses for the sandbox',
    example: '192.168.1.0/16,10.0.0.0/24',
  })
  @ValidateIf((_, value) => value !== undefined)
  @IsString()
  networkAllowList?: string

  @ApiPropertyOptional({
    description: 'Comma-separated list of allowed domains for the sandbox',
    example: 'example.com,*.cogbox.pazity.com',
  })
  @ValidateIf((_, value) => value !== undefined)
  @IsString()
  domainAllowList?: string

  @ApiPropertyOptional({
    description:
      'Per-sandbox egress policy. Enforced only when the runner has egress enforcement enabled. ' +
      'When set it takes precedence over networkBlockAll, networkAllowList and domainAllowList, so a non-null policy ' +
      'cannot be combined with them in one request. Send null to drop the policy and fall back to the legacy ' +
      'fields; null may be combined with a legacy-field update to clear both in one request.',
    type: EgressPolicyDto,
    nullable: true,
  })
  @ValidateIf((_, value) => value !== undefined && value !== null)
  @ValidateNested()
  @Type(() => EgressPolicyDto)
  egressPolicy?: EgressPolicyDto | null
}
