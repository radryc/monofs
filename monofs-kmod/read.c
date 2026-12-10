// SPDX-License-Identifier: GPL-2.0-only

#include <linux/fs.h>
#include <linux/mm.h>
#include <linux/pagemap.h>
#include <linux/string.h>
#include <linux/uio.h>

#include "monofs.h"

/*
 * Refresh the inode's namespace generation. PING is cached by the transport,
 * so walking a directory does not turn into one network round trip per dentry.
 * Returns true when the inode was invalidated.
 */
static bool monofs_refresh_remote_inode(struct inode *inode, bool invalidate_pages)
{
	struct monofs_inode_ctx *ctx = monofs_inode_ctx(inode);
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;
	u64 generation;
	bool changed = false;

	if (!ctx || !ctx->has_object_id || !monofs_native_connected(fsi))
		return false;

	if (monofs_native_generation(fsi, &generation))
		return false;

	if (!monofs_native_epoch_current(fsi, ctx) ||
	    ctx->generation != generation) {
		mutex_lock(&ctx->read_handle_lock);
		if (ctx->has_read_handle && monofs_native_connected(fsi))
			monofs_native_close(fsi, ctx->read_handle);
		ctx->has_read_handle = false;
		ctx->read_handle = 0;
		mutex_unlock(&ctx->read_handle_lock);

		ctx->generation = generation;
		ctx->epoch = READ_ONCE(fsi->native_epoch);
		ctx->attr_expires = jiffies;
		changed = true;
	}

	if (changed && invalidate_pages)
		invalidate_remote_inode(inode);
	return changed;
}

static int monofs_open_read_handle(struct inode *inode, struct monofs_inode_ctx *ctx,
				   struct monofs_fs_info *fsi)
{
	struct monofs_native_attr attr;
	int ret;

	ret = monofs_native_open(fsi, ctx->object_id, ctx->path,
				 &ctx->read_handle, &attr);
	if (ret)
		return ret;

	ctx->has_read_handle = true;
	ctx->generation = READ_ONCE(fsi->native_namespace_generation);
	ctx->epoch = READ_ONCE(fsi->native_epoch);
	monofs_apply_native_attr(inode, &attr);
	ctx->attr_expires = jiffies +
			    msecs_to_jiffies(fsi->native_attr_ttl_ms ?
					     fsi->native_attr_ttl_ms :
					     MONOFS_NATIVE_DEFAULT_ATTR_TTL_MS);
	return 0;
}

static int monofs_read_remote_page(struct inode *inode, loff_t offset, u32 len,
				   void *data, u32 *bytes_read, bool *eof)
{
	struct monofs_inode_ctx *ctx = monofs_inode_ctx(inode);
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;
	u32 max_read;
	int ret = 0;

	if (!ctx || !ctx->has_object_id || !monofs_native_connected(fsi))
		return -EIO;

	max_read = READ_ONCE(fsi->native_max_read_bytes);
	if (!max_read)
		max_read = MONOFS_NATIVE_MAX_READ_BYTES;
	if (len > max_read)
		len = max_read;
	if (!len) {
		*bytes_read = 0;
		*eof = true;
		return 0;
	}

	mutex_lock(&ctx->read_handle_lock);
	if (!ctx->has_read_handle) {
		ret = monofs_open_read_handle(inode, ctx, fsi);
		if (ret)
			goto out;
	}

	ret = monofs_native_read(fsi, ctx->read_handle, ctx->path, offset, len,
				 data, bytes_read, eof);
	if (ret == -ESTALE || ret == -ENOENT) {
		/*
		 * The gateway restarted or the namespace moved. Drop the stale
		 * handle and retry once with the path fallback.
		 */
		if (ctx->has_read_handle)
			monofs_native_close(fsi, ctx->read_handle);
		ctx->has_read_handle = false;
		ret = monofs_open_read_handle(inode, ctx, fsi);
		if (ret)
			goto out;
		ret = monofs_native_read(fsi, ctx->read_handle, ctx->path,
					 offset, len, data, bytes_read, eof);
	}

out:
	if (ret && ctx->has_read_handle) {
		monofs_native_close(fsi, ctx->read_handle);
		ctx->has_read_handle = false;
	}
	mutex_unlock(&ctx->read_handle_lock);
	return ret;
}

static int monofs_read_folio(struct file *file, struct folio *folio)
{
	struct inode *inode = folio->mapping->host;
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;
	loff_t offset = folio_pos(folio);
	size_t len = folio_size(folio);
	loff_t size = i_size_read(inode);
	u32 max_read = READ_ONCE(fsi->native_max_read_bytes);
	u32 to_read;
	u32 done = 0;
	u8 *kaddr;
	int ret = 0;

	(void)file;

	monofs_refresh_remote_inode(inode, false);

	if (offset >= size) {
		folio_zero_range(folio, 0, len);
		flush_dcache_folio(folio);
		folio_mark_uptodate(folio);
		folio_unlock(folio);
		return 0;
	}

	if (!max_read)
		max_read = MONOFS_NATIVE_MAX_READ_BYTES;

	to_read = len;
	if ((loff_t)to_read > size - offset)
		to_read = size - offset;

	kaddr = kmap_local_folio(folio, 0);
	while (done < to_read) {
		u32 chunk = to_read - done;
		u32 bytes_read = 0;
		bool eof = false;

		if (chunk > max_read)
			chunk = max_read;
		ret = monofs_read_remote_page(inode, offset + done, chunk,
					      kaddr + done, &bytes_read, &eof);
		if (ret)
			break;
		done += bytes_read;
		if (bytes_read < chunk || eof)
			break;
	}
	if (!ret && done < len)
		memset(kaddr + done, 0, len - done);
	kunmap_local(kaddr);

	if (ret) {
		folio_set_error(folio);
		folio_unlock(folio);
		return ret;
	}

	flush_dcache_folio(folio);
	folio_mark_uptodate(folio);
	folio_unlock(folio);
	return 0;
}

const struct address_space_operations monofs_remote_aops = {
	.read_folio = monofs_read_folio,
};

static int monofs_remote_open(struct inode *inode, struct file *file)
{
	if (file->f_mode & FMODE_WRITE)
		return -EROFS;

	monofs_refresh_remote_inode(inode, true);
	return generic_file_open(inode, file);
}

static ssize_t monofs_remote_read_iter(struct kiocb *iocb, struct iov_iter *to)
{
	struct inode *inode = file_inode(iocb->ki_filp);

	if (iocb->ki_flags & IOCB_WRITE)
		return -EROFS;

	monofs_refresh_remote_inode(inode, true);
	return generic_file_read_iter(iocb, to);
}

static int monofs_remote_mmap(struct file *file, struct vm_area_struct *vma)
{
	monofs_refresh_remote_inode(file_inode(file), true);
	return generic_file_mmap(file, vma);
}

const struct file_operations monofs_remote_file_operations = {
	.open = monofs_remote_open,
	.read_iter = monofs_remote_read_iter,
	.llseek = generic_file_llseek,
	.mmap = monofs_remote_mmap,
	.splice_read = filemap_splice_read,
};
