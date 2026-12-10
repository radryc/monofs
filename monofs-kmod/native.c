// SPDX-License-Identifier: GPL-2.0-only

#include <linux/errno.h>
#include <linux/in.h>
#include <linux/in6.h>
#include <linux/inet.h>
#include <linux/jiffies.h>
#include <linux/kernel.h>
#include <linux/net.h>
#include <linux/slab.h>
#include <linux/string.h>
#include <linux/uio.h>
#include <linux/utsname.h>
#include <net/net_namespace.h>
#include <net/sock.h>

#include "monofs.h"

#define MONOFS_NATIVE_MAGIC 0x53464e4dU
#define MONOFS_NATIVE_VERSION 1U
#define MONOFS_NATIVE_HEADER_LEN 52U

#define MONOFS_NATIVE_OPCODE_HELLO 0x0001U
#define MONOFS_NATIVE_OPCODE_MOUNT 0x0002U
#define MONOFS_NATIVE_OPCODE_LOOKUP 0x0010U
#define MONOFS_NATIVE_OPCODE_GETATTR 0x0011U
#define MONOFS_NATIVE_OPCODE_READDIR 0x0012U
#define MONOFS_NATIVE_OPCODE_STATFS 0x0014U
#define MONOFS_NATIVE_OPCODE_OPEN_READ 0x0020U
#define MONOFS_NATIVE_OPCODE_READ 0x0021U
#define MONOFS_NATIVE_OPCODE_CLOSE 0x0022U
#define MONOFS_NATIVE_OPCODE_PING 0x0031U

#define MONOFS_NATIVE_STATUS_OK 0U
#define MONOFS_NATIVE_STATUS_INVALID_REQUEST 1U
#define MONOFS_NATIVE_STATUS_AUTH 2U
#define MONOFS_NATIVE_STATUS_NOT_FOUND 3U
#define MONOFS_NATIVE_STATUS_NOT_DIR 4U
#define MONOFS_NATIVE_STATUS_IS_DIR 5U
#define MONOFS_NATIVE_STATUS_STALE_NAMESPACE 6U
#define MONOFS_NATIVE_STATUS_STALE_ROUTE 7U
#define MONOFS_NATIVE_STATUS_UNAVAILABLE 8U
#define MONOFS_NATIVE_STATUS_BACKEND_IO 9U
#define MONOFS_NATIVE_STATUS_CANCELLED 10U
#define MONOFS_NATIVE_STATUS_UNSUPPORTED 11U

#define MONOFS_NATIVE_MOUNT_FLAG_READONLY (1U << 0)
#define MONOFS_NATIVE_MOUNT_FLAG_DEBUG (1U << 2)

#define MONOFS_NATIVE_CAP_ROUTE_TTLS (1ULL << 0)
#define MONOFS_NATIVE_CAP_STATFS (1ULL << 1)
#define MONOFS_NATIVE_CAP_PATH_FALLBACK (1ULL << 2)

#define MONOFS_NATIVE_MAX_DIR_ENTRIES 4096U
#define MONOFS_NATIVE_HELLO_BODY_MAX 256U

struct monofs_native_frame {
	__le32 magic;
	__le16 version;
	__le16 opcode;
	__le32 flags;
	__le32 header_len;
	__le32 body_len;
	__le64 request_id;
	__le64 session_id;
	__le32 status;
	__le32 reserved;
	__le64 generation;
} __packed;

struct monofs_native_cursor {
	u8 *data;
	size_t len;
	size_t off;
};

struct monofs_native_addr {
	struct sockaddr_storage storage;
	int addrlen;
	int family;
};

static int monofs_native_status_to_errno(u32 status)
{
	switch (status) {
	case MONOFS_NATIVE_STATUS_OK:
		return 0;
	case MONOFS_NATIVE_STATUS_INVALID_REQUEST:
		return -EINVAL;
	case MONOFS_NATIVE_STATUS_AUTH:
		return -EACCES;
	case MONOFS_NATIVE_STATUS_NOT_FOUND:
		return -ENOENT;
	case MONOFS_NATIVE_STATUS_NOT_DIR:
		return -ENOTDIR;
	case MONOFS_NATIVE_STATUS_IS_DIR:
		return -EISDIR;
	case MONOFS_NATIVE_STATUS_STALE_NAMESPACE:
	case MONOFS_NATIVE_STATUS_STALE_ROUTE:
		return -ESTALE;
	case MONOFS_NATIVE_STATUS_UNAVAILABLE:
		return -EHOSTUNREACH;
	case MONOFS_NATIVE_STATUS_CANCELLED:
		return -EINTR;
	case MONOFS_NATIVE_STATUS_UNSUPPORTED:
		return -EOPNOTSUPP;
	default:
		return -EIO;
	}
}

static bool monofs_native_retryable(int err)
{
	switch (err) {
	case -EPIPE:
	case -ECONNRESET:
	case -ECONNREFUSED:
	case -ECONNABORTED:
	case -ENOTCONN:
	case -ETIMEDOUT:
	case -EAGAIN:
	case -EPROTO:
	case -EHOSTUNREACH:
	case -ENETUNREACH:
		return true;
	default:
		return false;
	}
}

static int monofs_native_cursor_require(struct monofs_native_cursor *cursor,
					size_t needed)
{
	if (cursor->off + needed > cursor->len)
		return -EPROTO;
	return 0;
}

static int monofs_native_put_u16(struct monofs_native_cursor *cursor, u16 value)
{
	__le16 tmp = cpu_to_le16(value);
	int ret = monofs_native_cursor_require(cursor, sizeof(tmp));

	if (ret)
		return ret;
	memcpy(cursor->data + cursor->off, &tmp, sizeof(tmp));
	cursor->off += sizeof(tmp);
	return 0;
}

static int monofs_native_put_u32(struct monofs_native_cursor *cursor, u32 value)
{
	__le32 tmp = cpu_to_le32(value);
	int ret = monofs_native_cursor_require(cursor, sizeof(tmp));

	if (ret)
		return ret;
	memcpy(cursor->data + cursor->off, &tmp, sizeof(tmp));
	cursor->off += sizeof(tmp);
	return 0;
}

static int monofs_native_put_u64(struct monofs_native_cursor *cursor, u64 value)
{
	__le64 tmp = cpu_to_le64(value);
	int ret = monofs_native_cursor_require(cursor, sizeof(tmp));

	if (ret)
		return ret;
	memcpy(cursor->data + cursor->off, &tmp, sizeof(tmp));
	cursor->off += sizeof(tmp);
	return 0;
}

static int monofs_native_put_bytes(struct monofs_native_cursor *cursor,
				   const void *data, size_t len)
{
	int ret = monofs_native_cursor_require(cursor, len);

	if (ret)
		return ret;
	if (len)
		memcpy(cursor->data + cursor->off, data, len);
	cursor->off += len;
	return 0;
}

static int monofs_native_put_string(struct monofs_native_cursor *cursor,
				    const char *value)
{
	size_t len = value ? strlen(value) : 0;
	int ret;

	if (len > U32_MAX)
		return -EINVAL;
	ret = monofs_native_put_u32(cursor, (u32)len);
	if (ret)
		return ret;
	return monofs_native_put_bytes(cursor, value, len);
}

static int monofs_native_get_u8(struct monofs_native_cursor *cursor, u8 *value)
{
	int ret = monofs_native_cursor_require(cursor, sizeof(*value));

	if (ret)
		return ret;
	*value = cursor->data[cursor->off++];
	return 0;
}

static int monofs_native_get_u16(struct monofs_native_cursor *cursor, u16 *value)
{
	__le16 tmp;
	int ret = monofs_native_cursor_require(cursor, sizeof(tmp));

	if (ret)
		return ret;
	memcpy(&tmp, cursor->data + cursor->off, sizeof(tmp));
	cursor->off += sizeof(tmp);
	*value = le16_to_cpu(tmp);
	return 0;
}

static int monofs_native_get_u32(struct monofs_native_cursor *cursor, u32 *value)
{
	__le32 tmp;
	int ret = monofs_native_cursor_require(cursor, sizeof(tmp));

	if (ret)
		return ret;
	memcpy(&tmp, cursor->data + cursor->off, sizeof(tmp));
	cursor->off += sizeof(tmp);
	*value = le32_to_cpu(tmp);
	return 0;
}

static int monofs_native_get_u64(struct monofs_native_cursor *cursor, u64 *value)
{
	__le64 tmp;
	int ret = monofs_native_cursor_require(cursor, sizeof(tmp));

	if (ret)
		return ret;
	memcpy(&tmp, cursor->data + cursor->off, sizeof(tmp));
	cursor->off += sizeof(tmp);
	*value = le64_to_cpu(tmp);
	return 0;
}

static int monofs_native_get_i64(struct monofs_native_cursor *cursor, s64 *value)
{
	u64 tmp;
	int ret = monofs_native_get_u64(cursor, &tmp);

	if (ret)
		return ret;
	*value = (s64)tmp;
	return 0;
}

static int monofs_native_get_bytes(struct monofs_native_cursor *cursor,
				   void *data, size_t len)
{
	int ret = monofs_native_cursor_require(cursor, len);

	if (ret)
		return ret;
	if (len)
		memcpy(data, cursor->data + cursor->off, len);
	cursor->off += len;
	return 0;
}

static int monofs_native_get_string(struct monofs_native_cursor *cursor,
				    char **value)
{
	u32 len;
	char *str;
	int ret;

	ret = monofs_native_get_u32(cursor, &len);
	if (ret)
		return ret;
	ret = monofs_native_cursor_require(cursor, len);
	if (ret)
		return ret;
	if (len > MONOFS_NATIVE_MAX_FRAME_BYTES)
		return -EPROTO;

	str = kmalloc(len + 1, GFP_KERNEL);
	if (!str)
		return -ENOMEM;
	memcpy(str, cursor->data + cursor->off, len);
	str[len] = '\0';
	cursor->off += len;
	*value = str;
	return 0;
}

static int monofs_native_get_attr(struct monofs_native_cursor *cursor,
				  struct monofs_native_attr *attr)
{
	int ret;

	memset(attr, 0, sizeof(*attr));
	ret = monofs_native_get_u64(cursor, &attr->ino);
	if (ret)
		return ret;
	ret = monofs_native_get_u32(cursor, &attr->mode);
	if (ret)
		return ret;
	ret = monofs_native_get_u64(cursor, &attr->size);
	if (ret)
		return ret;
	ret = monofs_native_get_i64(cursor, &attr->mtime);
	if (ret)
		return ret;
	ret = monofs_native_get_i64(cursor, &attr->atime);
	if (ret)
		return ret;
	ret = monofs_native_get_i64(cursor, &attr->ctime);
	if (ret)
		return ret;
	ret = monofs_native_get_u32(cursor, &attr->nlink);
	if (ret)
		return ret;
	ret = monofs_native_get_u32(cursor, &attr->uid);
	if (ret)
		return ret;
	ret = monofs_native_get_u32(cursor, &attr->gid);
	if (ret)
		return ret;
	attr->blocks = (attr->size + 511) >> 9;
	return 0;
}

static int monofs_native_send_all(struct socket *sock, const void *data,
				  size_t len)
{
	size_t done = 0;

	while (done < len) {
		struct msghdr msg = {};
		struct kvec iov = {
			.iov_base = (u8 *)data + done,
			.iov_len = len - done,
		};
		int ret = kernel_sendmsg(sock, &msg, &iov, 1, len - done);

		if (ret == -ERESTARTSYS)
			return -EINTR;
		if (ret == -EAGAIN)
			return -ETIMEDOUT;
		if (ret < 0)
			return ret;
		if (ret == 0)
			return -EPIPE;
		done += ret;
	}

	return 0;
}

static int monofs_native_recv_all(struct socket *sock, void *data, size_t len)
{
	size_t done = 0;

	while (done < len) {
		struct msghdr msg = {};
		struct kvec iov = {
			.iov_base = (u8 *)data + done,
			.iov_len = len - done,
		};
		int ret = kernel_recvmsg(sock, &msg, &iov, 1, len - done, 0);

		if (ret == -ERESTARTSYS)
			return -EINTR;
		if (ret == -EAGAIN)
			return -ETIMEDOUT;
		if (ret < 0)
			return ret;
		if (ret == 0)
			return -EPIPE;
		done += ret;
	}

	return 0;
}

static void monofs_native_sock_timeouts(struct monofs_fs_info *fsi)
{
	unsigned long timeout;

	if (!fsi->native_sock || !fsi->native_sock->sk)
		return;

	timeout = msecs_to_jiffies(fsi->mount_opts.timeout_ms);
	WRITE_ONCE(fsi->native_sock->sk->sk_rcvtimeo, timeout);
	WRITE_ONCE(fsi->native_sock->sk->sk_sndtimeo, timeout);
	fsi->native_sock->sk->sk_allocation = GFP_NOFS;
}

/*
 * Perform exactly one request/response exchange. The caller holds native_lock
 * and has already established a connection.
 */
static int monofs_native_roundtrip_once_locked(struct monofs_fs_info *fsi,
					       u16 opcode,
					       const void *request_body,
					       size_t request_len,
					       struct monofs_native_frame *reply_hdr,
					       u8 **reply_body)
{
	struct monofs_native_frame req = {
		.magic = cpu_to_le32(MONOFS_NATIVE_MAGIC),
		.version = cpu_to_le16(MONOFS_NATIVE_VERSION),
		.opcode = cpu_to_le16(opcode),
		.flags = cpu_to_le32(0),
		.header_len = cpu_to_le32(MONOFS_NATIVE_HEADER_LEN),
		.body_len = cpu_to_le32(request_len),
		.request_id = cpu_to_le64(++fsi->native_next_request_id),
		.session_id = cpu_to_le64(fsi->native_session_id),
		.status = cpu_to_le32(0),
		.reserved = cpu_to_le32(0),
		.generation = cpu_to_le64(fsi->native_namespace_generation),
	};
	u32 reply_body_len;
	u8 *body = NULL;
	int ret;

	if (!fsi->native_sock)
		return -ENOTCONN;
	if (request_len > fsi->native_max_frame_bytes)
		return -EINVAL;

	ret = monofs_native_send_all(fsi->native_sock, &req, sizeof(req));
	if (ret)
		return ret;
	if (request_len) {
		ret = monofs_native_send_all(fsi->native_sock, request_body,
					     request_len);
		if (ret)
			return ret;
	}

	ret = monofs_native_recv_all(fsi->native_sock, reply_hdr,
				     sizeof(*reply_hdr));
	if (ret)
		return ret;

	if (le32_to_cpu(reply_hdr->magic) != MONOFS_NATIVE_MAGIC ||
	    le16_to_cpu(reply_hdr->version) != MONOFS_NATIVE_VERSION ||
	    le32_to_cpu(reply_hdr->header_len) != MONOFS_NATIVE_HEADER_LEN ||
	    le16_to_cpu(reply_hdr->opcode) != opcode ||
	    le64_to_cpu(reply_hdr->request_id) != le64_to_cpu(req.request_id)) {
		return -EPROTO;
	}

	if (opcode != MONOFS_NATIVE_OPCODE_HELLO &&
	    opcode != MONOFS_NATIVE_OPCODE_MOUNT &&
	    le64_to_cpu(reply_hdr->session_id) != fsi->native_session_id) {
		return -EPROTO;
	}

	reply_body_len = le32_to_cpu(reply_hdr->body_len);
	if (reply_body_len > fsi->native_max_frame_bytes)
		return -EPROTO;

	if (reply_body_len) {
		body = kmalloc(reply_body_len, GFP_KERNEL);
		if (!body)
			return -ENOMEM;
		ret = monofs_native_recv_all(fsi->native_sock, body,
					     reply_body_len);
		if (ret) {
			kfree(body);
			return ret;
		}
	}

	fsi->native_namespace_generation =
		le64_to_cpu(reply_hdr->generation);
	WRITE_ONCE(fsi->native_ping_generation,
		   fsi->native_namespace_generation);

	ret = monofs_native_status_to_errno(le32_to_cpu(reply_hdr->status));
	if (ret) {
		kfree(body);
		return ret;
	}

	*reply_body = body;
	return 0;
}

static void monofs_native_disconnect_locked(struct monofs_fs_info *fsi)
{
	if (fsi->native_sock) {
		sock_release(fsi->native_sock);
		fsi->native_sock = NULL;
	}
	WRITE_ONCE(fsi->native_connected, false);
	fsi->native_session_id = 0;
}

static int monofs_native_parse_gateway(const char *gateway,
				       struct monofs_native_addr *addr)
{
	char *work;
	char *host;
	char *port_str;
	char *close_bracket;
	char *colon;
	u16 port;
	int ret = 0;

	if (!gateway || !*gateway)
		return -EINVAL;

	work = kstrdup(gateway, GFP_KERNEL);
	if (!work)
		return -ENOMEM;

	memset(addr, 0, sizeof(*addr));

	if (work[0] == '[') {
		close_bracket = strchr(work, ']');
		if (!close_bracket || close_bracket[1] != ':') {
			ret = -EINVAL;
			goto out;
		}
		*close_bracket = '\0';
		host = work + 1;
		port_str = close_bracket + 2;
	} else {
		colon = strrchr(work, ':');
		if (!colon) {
			ret = -EINVAL;
			goto out;
		}
		*colon = '\0';
		host = work;
		port_str = colon + 1;
	}

	if (!strcmp(host, "localhost"))
		host = "127.0.0.1";
	if (!*host || !*port_str) {
		ret = -EINVAL;
		goto out;
	}
	ret = kstrtou16(port_str, 10, &port);
	if (ret || port == 0) {
		ret = -EINVAL;
		goto out;
	}

	if (strchr(host, ':')) {
		struct sockaddr_in6 *sin6 = (struct sockaddr_in6 *)&addr->storage;

		if (!in6_pton(host, -1, (u8 *)&sin6->sin6_addr, '\0', NULL)) {
			ret = -EINVAL;
			goto out;
		}
		sin6->sin6_family = AF_INET6;
		sin6->sin6_port = htons(port);
		addr->family = AF_INET6;
		addr->addrlen = sizeof(*sin6);
	} else {
		struct sockaddr_in *sin = (struct sockaddr_in *)&addr->storage;
		u8 addr_bytes[4];

		if (!in4_pton(host, -1, addr_bytes, '\0', NULL)) {
			ret = -EINVAL;
			goto out;
		}
		sin->sin_family = AF_INET;
		sin->sin_port = htons(port);
		memcpy(&sin->sin_addr.s_addr, addr_bytes, sizeof(addr_bytes));
		addr->family = AF_INET;
		addr->addrlen = sizeof(*sin);
	}

out:
	kfree(work);
	return ret;
}

static int monofs_native_send_hello_locked(struct monofs_fs_info *fsi)
{
	u8 body[MONOFS_NATIVE_HELLO_BODY_MAX];
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor = {
		.data = body,
		.len = sizeof(body),
		.off = 0,
	};
	struct monofs_native_cursor reply;
	u8 *reply_body = NULL;
	u16 selected_version;
	u64 server_caps;
	u32 max_frame;
	u32 max_read;
	int ret;

	ret = monofs_native_put_u16(&cursor, MONOFS_NATIVE_VERSION);
	if (!ret)
		ret = monofs_native_put_u16(&cursor, MONOFS_NATIVE_VERSION);
	if (!ret)
		ret = monofs_native_put_u64(&cursor,
					    MONOFS_NATIVE_CAP_ROUTE_TTLS |
					    MONOFS_NATIVE_CAP_STATFS |
					    MONOFS_NATIVE_CAP_PATH_FALLBACK);
	if (!ret)
		ret = monofs_native_put_string(&cursor, "monofs-kmod");
	if (!ret)
		ret = monofs_native_put_string(&cursor, "0.2");
	if (!ret)
		ret = monofs_native_put_string(&cursor, utsname()->release);
	if (ret)
		return ret;

	ret = monofs_native_roundtrip_once_locked(fsi,
						  MONOFS_NATIVE_OPCODE_HELLO,
						  body, cursor.off,
						  &reply_hdr, &reply_body);
	if (ret)
		goto out;

	reply.data = reply_body;
	reply.len = le32_to_cpu(reply_hdr.body_len);
	reply.off = 0;

	ret = monofs_native_get_u16(&reply, &selected_version);
	if (!ret)
		ret = monofs_native_get_u64(&reply, &server_caps);
	if (!ret)
		ret = monofs_native_get_u32(&reply, &max_frame);
	if (!ret)
		ret = monofs_native_get_u32(&reply, &max_read);
	if (ret)
		goto out;

	if (selected_version != MONOFS_NATIVE_VERSION) {
		ret = -EPROTO;
		goto out;
	}
	if (!(server_caps & MONOFS_NATIVE_CAP_PATH_FALLBACK))
		pr_warn_ratelimited("monofs: gateway does not advertise path fallback; reconnect recovery is limited\n");

	if (max_frame > 0 && max_frame < MONOFS_NATIVE_MAX_FRAME_BYTES)
		fsi->native_max_frame_bytes = max_frame;
	if (max_read > 0 && max_read < MONOFS_NATIVE_MAX_READ_BYTES)
		fsi->native_max_read_bytes = max_read;
	if (fsi->native_max_read_bytes < PAGE_SIZE)
		fsi->native_max_read_bytes = PAGE_SIZE;

out:
	kfree(reply_body);
	return ret;
}

static int monofs_native_send_mount_locked(struct monofs_fs_info *fsi)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	struct monofs_native_cursor reply;
	u8 *body;
	u8 *reply_body = NULL;
	size_t auth_len = fsi->mount_opts.auth_token ?
			  strlen(fsi->mount_opts.auth_token) : 0;
	size_t client_len = strlen("monofs-kmod");
	size_t body_len;
	u32 mount_flags = MONOFS_NATIVE_MOUNT_FLAG_READONLY;
	u8 guardian_visible;
	u32 ttl;
	int ret;

	if (fsi->mount_opts.debug)
		mount_flags |= MONOFS_NATIVE_MOUNT_FLAG_DEBUG;

	body_len = 4 + (4 + client_len) + (4 + 0) + (4 + auth_len);
	body = kmalloc(body_len, GFP_KERNEL);
	if (!body)
		return -ENOMEM;

	cursor.data = body;
	cursor.len = body_len;
	cursor.off = 0;

	ret = monofs_native_put_u32(&cursor, mount_flags);
	if (!ret)
		ret = monofs_native_put_string(&cursor, "monofs-kmod");
	if (!ret)
		ret = monofs_native_put_string(&cursor, "");
	if (!ret)
		ret = monofs_native_put_string(&cursor,
					       fsi->mount_opts.auth_token ?
					       fsi->mount_opts.auth_token : "");
	if (ret) {
		kfree(body);
		return ret;
	}

	ret = monofs_native_roundtrip_once_locked(fsi,
						  MONOFS_NATIVE_OPCODE_MOUNT,
						  body, cursor.off,
						  &reply_hdr, &reply_body);
	kfree(body);
	if (ret)
		goto out;

	reply.data = reply_body;
	reply.len = le32_to_cpu(reply_hdr.body_len);
	reply.off = 0;

	ret = monofs_native_get_u64(&reply, &fsi->cluster_version);
	if (!ret)
		ret = monofs_native_get_u64(&reply,
					    &fsi->native_namespace_generation);
	if (!ret)
		ret = monofs_native_get_u8(&reply, &guardian_visible);
	if (!ret)
		ret = monofs_native_get_bytes(&reply,
					      fsi->native_root_object_id,
					      MONOFS_NATIVE_OBJECT_ID_LEN);
	if (!ret)
		ret = monofs_native_get_attr(&reply, &fsi->native_root_attr);
	if (!ret) {
		ret = monofs_native_get_u32(&reply, &ttl);
		if (!ret)
			fsi->native_entry_ttl_ms = ttl;
	}
	if (!ret) {
		ret = monofs_native_get_u32(&reply, &ttl);
		if (!ret)
			fsi->native_attr_ttl_ms = ttl;
	}
	if (!ret) {
		ret = monofs_native_get_u32(&reply, &ttl);
		if (!ret)
			fsi->native_dir_ttl_ms = ttl;
	}
	if (!ret) {
		ret = monofs_native_get_u32(&reply, &ttl);
		if (!ret)
			fsi->native_route_ttl_ms = ttl;
	}
	if (ret)
		goto out;

	fsi->native_session_id = le64_to_cpu(reply_hdr.session_id);
	if (!fsi->native_session_id) {
		ret = -EPROTO;
		goto out;
	}
	if (!fsi->native_entry_ttl_ms)
		fsi->native_entry_ttl_ms = MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS;
	if (!fsi->native_attr_ttl_ms)
		fsi->native_attr_ttl_ms = MONOFS_NATIVE_DEFAULT_ATTR_TTL_MS;
	if (!fsi->native_dir_ttl_ms)
		fsi->native_dir_ttl_ms = MONOFS_NATIVE_DEFAULT_DIR_TTL_MS;
	if (!fsi->native_route_ttl_ms)
		fsi->native_route_ttl_ms = MONOFS_NATIVE_DEFAULT_ROUTE_TTL_MS;
	if (fsi->mount_opts.entry_ttl_ms)
		fsi->native_entry_ttl_ms = fsi->mount_opts.entry_ttl_ms;
	if (fsi->mount_opts.attr_ttl_ms)
		fsi->native_attr_ttl_ms = fsi->mount_opts.attr_ttl_ms;
	if (fsi->mount_opts.dir_ttl_ms)
		fsi->native_dir_ttl_ms = fsi->mount_opts.dir_ttl_ms;

	/* The root inode number always wins so VFS does not see duplicate inos. */
	(void)guardian_visible;
	fsi->native_root_attr.ino = MONOFS_ROOT_INO;
	WRITE_ONCE(fsi->native_connected, true);
	fsi->native_epoch++;
	fsi->native_ping_generation = fsi->native_namespace_generation;
	fsi->native_ping_expires = jiffies +
				  msecs_to_jiffies(fsi->native_entry_ttl_ms);

out:
	kfree(reply_body);
	return ret;
}

static int monofs_native_connect_locked(struct monofs_fs_info *fsi)
{
	struct monofs_native_addr addr;
	struct socket *sock = NULL;
	struct net *net;
	int ret;

	monofs_native_disconnect_locked(fsi);

	if (!fsi->native_net) {
		struct net *current_net = current->nsproxy ?
					  current->nsproxy->net_ns : &init_net;

		fsi->native_net = get_net(current_net);
	}
	net = fsi->native_net;

	ret = monofs_native_parse_gateway(fsi->mount_opts.gateway, &addr);
	if (ret)
		return ret;

	ret = sock_create_kern(net, addr.family, SOCK_STREAM,
			       IPPROTO_TCP, &sock);
	if (ret)
		return ret;

	fsi->native_sock = sock;
	monofs_native_sock_timeouts(fsi);
	fsi->native_next_request_id = 0;
	fsi->native_session_id = 0;
	fsi->native_max_frame_bytes = MONOFS_NATIVE_MAX_FRAME_BYTES;
	fsi->native_max_read_bytes = MONOFS_NATIVE_MAX_READ_BYTES;

	ret = kernel_connect(sock, (struct sockaddr *)&addr.storage,
			     addr.addrlen, 0);
	if (ret)
		goto error;

	ret = monofs_native_send_hello_locked(fsi);
	if (ret)
		goto error;

	ret = monofs_native_send_mount_locked(fsi);
	if (ret)
		goto error;

	return 0;

error:
	monofs_native_disconnect_locked(fsi);
	return ret;
}

static void monofs_native_count_request(struct monofs_fs_info *fsi, u16 opcode)
{
	atomic64_inc(&fsi->stat_requests);

	switch (opcode) {
	case MONOFS_NATIVE_OPCODE_PING:
		atomic64_inc(&fsi->stat_ping);
		break;
	case MONOFS_NATIVE_OPCODE_LOOKUP:
		atomic64_inc(&fsi->stat_lookup);
		break;
	case MONOFS_NATIVE_OPCODE_GETATTR:
		atomic64_inc(&fsi->stat_getattr);
		break;
	case MONOFS_NATIVE_OPCODE_READDIR:
		atomic64_inc(&fsi->stat_readdir);
		break;
	case MONOFS_NATIVE_OPCODE_STATFS:
		atomic64_inc(&fsi->stat_statfs);
		break;
	case MONOFS_NATIVE_OPCODE_OPEN_READ:
		atomic64_inc(&fsi->stat_open);
		break;
	case MONOFS_NATIVE_OPCODE_READ:
		atomic64_inc(&fsi->stat_read);
		break;
	case MONOFS_NATIVE_OPCODE_CLOSE:
		atomic64_inc(&fsi->stat_close);
		break;
	default:
		break;
	}
}

static int monofs_native_roundtrip(struct monofs_fs_info *fsi,
				   u16 opcode,
				   const void *request_body,
				   size_t request_len,
				   struct monofs_native_frame *reply_hdr,
				   u8 **reply_body)
{
	int ret;

	monofs_native_count_request(fsi, opcode);

	mutex_lock(&fsi->native_lock);

	if (!fsi->native_sock) {
		ret = monofs_native_connect_locked(fsi);
		if (ret)
			goto out;
	}

	ret = monofs_native_roundtrip_once_locked(fsi, opcode, request_body,
						  request_len, reply_hdr,
						  reply_body);
	if (ret && monofs_native_retryable(ret)) {
		fsi->native_io_error_count++;
		monofs_native_disconnect_locked(fsi);
		ret = monofs_native_connect_locked(fsi);
		if (!ret) {
			fsi->native_reconnect_count++;
			ret = monofs_native_roundtrip_once_locked(fsi, opcode,
								  request_body,
								  request_len,
								  reply_hdr,
								  reply_body);
		}
	}

out:
	mutex_unlock(&fsi->native_lock);

	if (ret && fsi->mount_opts.debug)
		pr_info_ratelimited("monofs: native request opcode=0x%x failed: %d\n",
				    opcode, ret);
	return ret;
}

int monofs_native_mount(struct monofs_fs_info *fsi)
{
	int ret;

	if (!fsi->mount_opts.gateway)
		return -EINVAL;

	mutex_lock(&fsi->native_lock);
	ret = monofs_native_connect_locked(fsi);
	mutex_unlock(&fsi->native_lock);
	return ret;
}

void monofs_native_disconnect(struct monofs_fs_info *fsi)
{
	if (!fsi)
		return;

	mutex_lock(&fsi->native_lock);
	monofs_native_disconnect_locked(fsi);
	mutex_unlock(&fsi->native_lock);
}

int monofs_native_generation(struct monofs_fs_info *fsi, u64 *generation)
{
	struct monofs_native_frame reply_hdr;
	unsigned long expires;
	unsigned long ttl;
	u64 cached;
	u8 *reply_body = NULL;
	int ret;

	if (!generation)
		return -EINVAL;
	if (!monofs_native_connected(fsi))
		return -ENOTCONN;

	cached = READ_ONCE(fsi->native_ping_generation);
	expires = READ_ONCE(fsi->native_ping_expires);
	if (time_before(jiffies, expires)) {
		*generation = cached;
		return 0;
	}

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_PING,
				      NULL, 0, &reply_hdr, &reply_body);
	kfree(reply_body);
	if (ret)
		return ret;

	*generation = READ_ONCE(fsi->native_namespace_generation);
	WRITE_ONCE(fsi->native_ping_generation, *generation);
	ttl = msecs_to_jiffies(fsi->native_entry_ttl_ms);
	if (!ttl)
		ttl = 1;
	WRITE_ONCE(fsi->native_ping_expires, jiffies + ttl);
	return 0;
}

int monofs_native_lookup(struct monofs_fs_info *fsi,
			 const u8 parent_object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
			 const char *parent_path,
			 const char *name,
			 struct monofs_native_lookup_reply *reply)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	struct monofs_native_cursor response;
	u8 *body;
	u8 *reply_body = NULL;
	size_t name_len = strlen(name);
	size_t parent_len = parent_path ? strlen(parent_path) : 0;
	size_t body_len = MONOFS_NATIVE_OBJECT_ID_LEN + 4 + name_len +
			  4 + parent_len;
	u8 found;
	int ret;

	memset(reply, 0, sizeof(*reply));

	body = kmalloc(body_len, GFP_KERNEL);
	if (!body)
		return -ENOMEM;
	cursor.data = body;
	cursor.len = body_len;
	cursor.off = 0;

	ret = monofs_native_put_bytes(&cursor, parent_object_id,
				      MONOFS_NATIVE_OBJECT_ID_LEN);
	if (!ret)
		ret = monofs_native_put_string(&cursor, name);
	if (!ret)
		ret = monofs_native_put_string(&cursor,
					       parent_path ? parent_path : "");
	if (ret)
		goto out;

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_LOOKUP,
				      body, cursor.off, &reply_hdr, &reply_body);
	if (ret)
		goto out;

	response.data = reply_body;
	response.len = le32_to_cpu(reply_hdr.body_len);
	response.off = 0;

	ret = monofs_native_get_u8(&response, &found);
	if (!ret)
		ret = monofs_native_get_u32(&response, &reply->entry_ttl_ms);
	if (ret)
		goto out;
	reply->found = found != 0;
	if (reply->found) {
		ret = monofs_native_get_bytes(&response, reply->object_id,
					      MONOFS_NATIVE_OBJECT_ID_LEN);
		if (!ret)
			ret = monofs_native_get_attr(&response, &reply->attr);
	}

out:
	kfree(body);
	kfree(reply_body);
	return ret;
}

int monofs_native_getattr(struct monofs_fs_info *fsi,
			  const u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
			  const char *path,
			  struct monofs_native_getattr_reply *reply)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	struct monofs_native_cursor response;
	size_t path_len = path ? strlen(path) : 0;
	size_t body_len = MONOFS_NATIVE_OBJECT_ID_LEN + 4 + path_len;
	u8 *body;
	u8 *reply_body = NULL;
	u8 found;
	int ret;

	memset(reply, 0, sizeof(*reply));

	body = kmalloc(body_len, GFP_KERNEL);
	if (!body)
		return -ENOMEM;
	cursor.data = body;
	cursor.len = body_len;
	cursor.off = 0;

	ret = monofs_native_put_bytes(&cursor, object_id,
				      MONOFS_NATIVE_OBJECT_ID_LEN);
	if (!ret)
		ret = monofs_native_put_string(&cursor, path ? path : "");
	if (ret)
		goto out;

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_GETATTR,
				      body, cursor.off, &reply_hdr, &reply_body);
	if (ret)
		goto out;

	response.data = reply_body;
	response.len = le32_to_cpu(reply_hdr.body_len);
	response.off = 0;

	ret = monofs_native_get_u8(&response, &found);
	if (!ret)
		ret = monofs_native_get_u32(&response, &reply->attr_ttl_ms);
	if (ret)
		goto out;
	reply->found = found != 0;
	if (reply->found)
		ret = monofs_native_get_attr(&response, &reply->attr);

out:
	kfree(body);
	kfree(reply_body);
	return ret;
}

int monofs_native_readdir(struct monofs_fs_info *fsi,
			  const u8 dir_object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
			  const char *path,
			  u64 cookie,
			  u32 max_entries,
			  u32 max_bytes,
			  struct monofs_native_readdir_reply *reply)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	struct monofs_native_cursor response;
	size_t path_len = path ? strlen(path) : 0;
	size_t body_len = MONOFS_NATIVE_OBJECT_ID_LEN + 8 + 4 + 4 +
			  4 + path_len;
	u8 *body;
	u8 *reply_body = NULL;
	u32 count;
	u32 i;
	u8 eof;
	int ret;

	memset(reply, 0, sizeof(*reply));

	body = kmalloc(body_len, GFP_KERNEL);
	if (!body)
		return -ENOMEM;
	cursor.data = body;
	cursor.len = body_len;
	cursor.off = 0;

	ret = monofs_native_put_bytes(&cursor, dir_object_id,
				      MONOFS_NATIVE_OBJECT_ID_LEN);
	if (!ret)
		ret = monofs_native_put_u64(&cursor, cookie);
	if (!ret)
		ret = monofs_native_put_u32(&cursor, max_entries);
	if (!ret)
		ret = monofs_native_put_u32(&cursor, max_bytes);
	if (!ret)
		ret = monofs_native_put_string(&cursor, path ? path : "");
	if (ret)
		goto out;

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_READDIR,
				      body, cursor.off, &reply_hdr, &reply_body);
	if (ret)
		goto out;

	response.data = reply_body;
	response.len = le32_to_cpu(reply_hdr.body_len);
	response.off = 0;

	ret = monofs_native_get_u32(&response, &reply->dir_ttl_ms);
	if (!ret)
		ret = monofs_native_get_u64(&response, &reply->next_cookie);
	if (!ret)
		ret = monofs_native_get_u8(&response, &eof);
	if (!ret)
		ret = monofs_native_get_u32(&response, &count);
	if (ret)
		goto out;

	reply->eof = eof != 0;
	reply->entry_count = count;
	if (!count)
		goto out;
	if (count > MONOFS_NATIVE_MAX_DIR_ENTRIES ||
	    count > (response.len - response.off) / (4 + 16 + 8 + 4)) {
		ret = -EPROTO;
		goto out;
	}

	reply->entries = kcalloc(count, sizeof(*reply->entries), GFP_KERNEL);
	if (!reply->entries) {
		ret = -ENOMEM;
		goto out;
	}

	for (i = 0; i < count; i++) {
		ret = monofs_native_get_string(&response,
					       &reply->entries[i].name);
		if (!ret)
			ret = monofs_native_get_bytes(&response,
						      reply->entries[i].object_id,
						      MONOFS_NATIVE_OBJECT_ID_LEN);
		if (!ret)
			ret = monofs_native_get_u64(&response,
						    &reply->entries[i].ino);
		if (!ret)
			ret = monofs_native_get_u32(&response,
						    &reply->entries[i].mode);
		if (ret)
			goto out;
	}

out:
	kfree(body);
	kfree(reply_body);
	if (ret)
		monofs_native_readdir_free(reply);
	return ret;
}

void monofs_native_readdir_free(struct monofs_native_readdir_reply *reply)
{
	u32 i;

	if (!reply || !reply->entries)
		return;

	for (i = 0; i < reply->entry_count; i++)
		kfree(reply->entries[i].name);
	kfree(reply->entries);
	reply->entries = NULL;
	reply->entry_count = 0;
}

int monofs_native_statfs(struct monofs_fs_info *fsi,
			 struct monofs_native_statfs_reply *reply)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor response;
	u8 *reply_body = NULL;
	int ret;

	memset(reply, 0, sizeof(*reply));

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_STATFS,
				      NULL, 0, &reply_hdr, &reply_body);
	if (ret)
		goto out;

	response.data = reply_body;
	response.len = le32_to_cpu(reply_hdr.body_len);
	response.off = 0;

	ret = monofs_native_get_u64(&response, &reply->blocks);
	if (!ret)
		ret = monofs_native_get_u64(&response, &reply->bfree);
	if (!ret)
		ret = monofs_native_get_u64(&response, &reply->bavail);
	if (!ret)
		ret = monofs_native_get_u64(&response, &reply->files);
	if (!ret)
		ret = monofs_native_get_u64(&response, &reply->ffree);
	if (!ret)
		ret = monofs_native_get_u32(&response, &reply->bsize);
	if (!ret)
		ret = monofs_native_get_u32(&response, &reply->frsize);
	if (!ret)
		ret = monofs_native_get_u32(&response, &reply->name_len);
out:
	kfree(reply_body);
	return ret;
}

int monofs_native_open(struct monofs_fs_info *fsi,
		       const u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
		       const char *path,
		       u64 *handle_id,
		       struct monofs_native_attr *attr)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	struct monofs_native_cursor response;
	size_t path_len = path ? strlen(path) : 0;
	size_t body_len = MONOFS_NATIVE_OBJECT_ID_LEN + 4 + path_len;
	u8 *body;
	u8 *reply_body = NULL;
	u32 route_ttl_ms;
	int ret;

	if (path_len > MONOFS_NATIVE_MAX_FRAME_BYTES)
		return -EINVAL;

	body = kmalloc(body_len, GFP_KERNEL);
	if (!body)
		return -ENOMEM;
	cursor.data = body;
	cursor.len = body_len;
	cursor.off = 0;

	ret = monofs_native_put_bytes(&cursor, object_id,
				      MONOFS_NATIVE_OBJECT_ID_LEN);
	if (!ret)
		ret = monofs_native_put_string(&cursor, path ? path : "");
	if (ret)
		goto out;

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_OPEN_READ,
				      body, cursor.off, &reply_hdr, &reply_body);
	if (ret)
		goto out;

	response.data = reply_body;
	response.len = le32_to_cpu(reply_hdr.body_len);
	response.off = 0;

	ret = monofs_native_get_u64(&response, handle_id);
	if (!ret)
		ret = monofs_native_get_attr(&response, attr);
	if (!ret) {
		ret = monofs_native_get_u32(&response, &route_ttl_ms);
		if (!ret && route_ttl_ms)
			fsi->native_route_ttl_ms = route_ttl_ms;
	}

out:
	kfree(body);
	kfree(reply_body);
	return ret;
}

int monofs_native_read(struct monofs_fs_info *fsi,
		       u64 handle_id,
		       const char *path,
		       u64 offset,
		       u32 length,
		       void *data,
		       u32 *bytes_read,
		       bool *eof)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	struct monofs_native_cursor response;
	size_t path_len = path ? strlen(path) : 0;
	size_t body_len = 8 + 8 + 4 + 4 + path_len;
	u8 *body;
	u8 *reply_body = NULL;
	u32 payload_len;
	u8 eof_byte;
	int ret;

	if (length > fsi->native_max_read_bytes)
		return -EINVAL;
	if (path_len > MONOFS_NATIVE_MAX_FRAME_BYTES)
		return -EINVAL;

	body = kmalloc(body_len, GFP_KERNEL);
	if (!body)
		return -ENOMEM;
	cursor.data = body;
	cursor.len = body_len;
	cursor.off = 0;

	ret = monofs_native_put_u64(&cursor, handle_id);
	if (!ret)
		ret = monofs_native_put_u64(&cursor, offset);
	if (!ret)
		ret = monofs_native_put_u32(&cursor, length);
	if (!ret)
		ret = monofs_native_put_string(&cursor, path ? path : "");
	if (ret)
		goto out;

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_READ,
				      body, cursor.off, &reply_hdr, &reply_body);
	if (ret)
		goto out;

	response.data = reply_body;
	response.len = le32_to_cpu(reply_hdr.body_len);
	response.off = 0;

	ret = monofs_native_get_u8(&response, &eof_byte);
	if (!ret)
		ret = monofs_native_get_u32(&response, &payload_len);
	if (!ret && payload_len > length)
		ret = -EPROTO;
	if (!ret)
		ret = monofs_native_get_bytes(&response, data, payload_len);
	if (!ret) {
		*bytes_read = payload_len;
		*eof = eof_byte != 0;
		atomic64_add(payload_len, &fsi->stat_bytes_read);
	}

out:
	kfree(body);
	kfree(reply_body);
	return ret;
}

int monofs_native_close(struct monofs_fs_info *fsi, u64 handle_id)
{
	struct monofs_native_frame reply_hdr;
	struct monofs_native_cursor cursor;
	u8 *body;
	u8 *reply_body = NULL;
	int ret;

	body = kmalloc(8, GFP_KERNEL);
	if (!body)
		return -ENOMEM;
	cursor.data = body;
	cursor.len = 8;
	cursor.off = 0;

	ret = monofs_native_put_u64(&cursor, handle_id);
	if (ret)
		goto out;

	ret = monofs_native_roundtrip(fsi, MONOFS_NATIVE_OPCODE_CLOSE,
				      body, cursor.off, &reply_hdr, &reply_body);
out:
	kfree(body);
	kfree(reply_body);
	return ret;
}
