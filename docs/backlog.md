# Backlog

Some implementations haven't been fully completed in order to make initial plugin simple.

## Cached Client

COMPLETED: ~~Currently each rquest spins up a new artifactory client. We believe this will cause issues soon.~~

## Rollback

Utilize WAL(Write-Ahead Log) to rollback in case of Artifactory API failure.

## Configurable Client Timeout

COMPLETED: ~~Client timeout should be varied by organization/artifactory instance. Sometime we want to fail fast. Sometime, we want to wait for queue processing.~~

`client_timeout` sets one time limit for each JFrog operation, including retries and response reads.

## HTTP Client Replacement

COMPLETED: ~~jfrog-client-go heavily wrapps http client and doesn't leave us wiggle room to tweak. Whether we'll replace only http client or entire library and create our own is to be determined.~~

The plugin uses one Go HTTP client per mount. It still uses JFrog SDK types for request and
response data.

## Revoke Token

Even a generated token has TTL, we should be able to revoke it via plugin.
