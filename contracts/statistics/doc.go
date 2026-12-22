/*
Package statistics implements Statistics contract which is deployed to FS chain.

Statistics contract stores container usage reports, epoch billing statistics,
per-user space totals, and container/user space quotas.

# Contract notifications

ContainerQuotaSet notification. Produced when a container's size quota is set
or updated.

	ContainerQuotaSet
	  - name: ContainerID
	    type: Hash256
	  - name: LimitValue
	    type: Integer
	  - name: Hard
	    type: Boolean

UserQuotaSet notification. Produced when a user's size quota is set or updated.

	UserQuotaSet
	  - name: UserID
	    type: ByteArray # 25 byte N3 address
	  - name: LimitValue
	    type: Integer
	  - name: Hard
	    type: Boolean
*/
package statistics

/*
Contract storage model.

# Summary
Current conventions:
 <cid>: 32-byte container identifier (SHA-256 hash of container data)
 <owner>: 25-byte NEO3 address of a container owner
 <account>: 20-byte NEO3 script hash

Key-value storage format:
 - 0x00<cid> -> std.Serialize(ContainerNodeReportSummary)
   total container size and object count reported by storage nodes
 - 0x01<cid><account> -> std.Serialize(ContainerNodeReport)
   latest report submitted by a storage node for a container
 - 0x02<cid><account> -> std.Serialize(ContainerEpochBillingStat)
   epoch billing statistics per container and storage node
 - 0x03<owner> -> uint64
   total space used across all containers owned by a user
 - 0x04<cid> -> std.Serialize(Quota)
   container size quota
 - 0x05<owner> -> std.Serialize(Quota)
   user size quota across all owned containers
 - 0x80 -> interop.Hash160
   Netmap contract reference
 - 0x81 -> interop.Hash160
   Container contract reference
 - 0xfd -> int
   migration state (0 = not started, 1 = in progress, 2 = done)
 - 0xfe -> int
   active migration phase (temporary, deleted on completion)
 - 0xff -> []byte
   active migration cursor (temporary, deleted on completion)
*/
