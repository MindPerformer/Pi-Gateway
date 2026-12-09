// 101 confirms a protocol upgrade; other informational responses are not success.
export function isSuccessfulHttpStatus(status: number): boolean {
    return status === 101 || (status >= 200 && status < 300)
}
