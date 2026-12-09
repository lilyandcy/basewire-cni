# Security Policy

## Supported Versions

BaseWire CNI is currently in **Active Preview**. Security fixes are applied to the `main` branch and included in subsequent tagged releases.

| Version | Supported |
| --- | --- |
| `main` / latest preview release | Yes |
| Older pre-release snapshots | No |

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues, discussions, or pull requests.

Instead, use GitHub's private vulnerability reporting for this repository:

- **Private Security Advisories**: <https://github.com/seguler/basewire-cni/security/advisories/new>

When reporting an issue, please include as much of the following as possible:

- A clear description of the vulnerability and its potential impact (e.g., `NetworkPolicy` bypass, host privilege escalation, IPAM/CNI plugin flaw, or `nftables` injection).
- Steps to reproduce or a minimal proof of concept.
- Affected commit SHA, release tag, Kubernetes version, and node OS/kernel version.
- Any suggested mitigations or patches.

## Disclosure Process

1. Maintainers will acknowledge receipt of your report within **5 business days**.
2. We will work with you to validate the issue, assess severity, and develop a fix privately.
3. Once a fix is ready, we will publish a release and coordinate public advisory disclosure with you.
