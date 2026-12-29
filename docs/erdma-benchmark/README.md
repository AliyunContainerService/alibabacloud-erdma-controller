# eRDMA 单/双物理网卡 基准测试 Runbook

> 面向后续 agent / 运维的可直接执行方案：在 ACK GPU 节点上用 eRDMA 做 **verbs 层带宽（perftest）**
> 与 **NCCL 跨节点集合通信** 测试，覆盖 **单网卡** 和 **双物理网卡** 两种场景。
>
> 所有 manifest 用 `podAntiAffinity` 自动落到 2 个不同的 eRDMA 节点，无需写死 nodeName。

## 适用场景

- 验证 eRDMA 节点间 RDMA 通路是否正常（perftest）。
- 验证 NCCL 能否走 eRDMA（RoCEv2）做跨节点集合通信、是否走 GDR。
- 测试 **双物理 eRDMA 网卡** 的并发通信与 rail 使用情况。

## 前置条件

- 集群有 ≥2 个带 eRDMA 的节点（节点标签 `aliyun.accelerator/erdma: "true"`），且已部署 `alibabacloud-erdma-controller` + eRDMA agent、`aliyun/erdma` 资源可分配。
- NCCL 测试需要 GPU 节点。
- `kubectl` 可访问集群。

## 测试镜像

```text
registry.cn-hangzhou.aliyuncs.com/wangbs/erdma:nccl-slim
```

一个镜像同时含 perftest 和 NCCL 测试所需的工具：

| 组件 | 内容 |
| ------ | ------ |
| 基础 | Ubuntu 22.04 + CUDA runtime |
| eRDMA verbs | `rdma-core`（含 **erdma provider**）+ `perftest`（ib_send_bw / ib_write_bw / ib_write_lat）+ `ibv_devinfo` |
| NCCL | `libnccl` + 全部 `nccl-tests` `*_perf` 二进制 |
| 启动 | OpenMPI 4.1.2 + openssh（跨 pod mpirun） |

> CUDA driver（`libcuda`）由 nvidia-container-runtime 从宿主挂入，不打进镜像。

### 重新构建镜像

`:nccl-slim` 派生自完整镜像 `:nccl`（见 [`Dockerfile`](./Dockerfile)，含 nccl-tests 源码编译，**必须 x86_64**）。构建 slim 见 [`nccl-slim/`](./nccl-slim)（多阶段，从 `:nccl` 里挑运行期文件，本地有 `:nccl` 即可）：

```bash
# 1) 首次 / NCCL 版本变更时，先构建完整镜像 :nccl
git clone --branch v2.13.10 --depth 1 https://github.com/NVIDIA/nccl-tests.git nccl-tests && rm -rf nccl-tests/.git
docker build -t registry.cn-hangzhou.aliyuncs.com/wangbs/erdma:nccl .

# 2) 构建 slim（arm 机器把 docker build 换成 docker buildx build --platform linux/amd64 ... --push）
cd nccl-slim
docker build -t registry.cn-hangzhou.aliyuncs.com/wangbs/erdma:nccl-slim . && docker push $_
```

---

## 一、快速开始（NCCL 端到端）

```bash
cd docs/erdma-benchmark
kubectl apply -f nccl-pods.yaml
kubectl wait --for=condition=Ready pod -l app=nccl-test --timeout=360s

# 自动建 SSH 互信、探测 GID 网段，依次跑单网卡 / 单网卡+GDR：
./nccl-bench.sh
# 跑双物理网卡聚合（需每节点 8 GPU）：
GPUS_PER_NODE=8 ./nccl-bench.sh
```

清理：`kubectl delete -f nccl-pods.yaml`

---

## 二、perftest（verbs 层，单/双网卡）

```bash
kubectl apply -f perftest-pods.yaml
kubectl wait --for=condition=Ready pod -l app=erdma-perftest --timeout=300s
SRV=$(kubectl get pod -l app=erdma-perftest -o jsonpath='{.items[0].metadata.name}')
CLI=$(kubectl get pod -l app=erdma-perftest -o jsonpath='{.items[1].metadata.name}')
SRV_IP=$(kubectl get pod "$SRV" -o jsonpath='{.status.podIP}')
```

先确认设备与 **RoCEv2-IPv4 GID index**（每块网卡可能不同！）：

```bash
kubectl exec "$SRV" -- ibv_devinfo -d erdma_0 -v | grep -E "GID\[|state:|active_mtu"
# GID[N] 里 ::ffff:<IPv4> 那一行的 N 就是要用的 GID index
```

**单网卡** ib_write_bw：

```bash
kubectl exec "$SRV" -- sh -c 'ib_write_bw -d erdma_0 -x <GID_IDX> -F --report_gbits -D 15' &  # server
kubectl exec "$CLI" -- sh -c "ib_write_bw -d erdma_0 -x <GID_IDX> -F --report_gbits -D 15 $SRV_IP"  # client
```

**双网卡并发**（各起一个实例、不同端口，同时打流量看聚合）：

```bash
kubectl exec "$SRV" -- sh -c '
  ib_write_bw -d erdma_0 -x <GID0> -p 18515 -F --report_gbits -D 15 >/tmp/s0.log 2>&1 &
  ib_write_bw -d erdma_1 -x <GID1> -p 18516 -F --report_gbits -D 15 >/tmp/s1.log 2>&1 &
  wait' &
kubectl exec "$CLI" -- sh -c "
  ib_write_bw -d erdma_0 -x <GID0> -p 18515 -F --report_gbits -D 15 $SRV_IP >/tmp/c0.log 2>&1 &
  ib_write_bw -d erdma_1 -x <GID1> -p 18516 -F --report_gbits -D 15 $SRV_IP >/tmp/c1.log 2>&1 &
  wait; tail -n2 /tmp/c0.log /tmp/c1.log"
```

清理：`kubectl delete -f perftest-pods.yaml`

---

## 三、NCCL 跨节点（手动，理解每一步）

`nccl-bench.sh` 已把下述步骤自动化；手动跑时：

### 3.1 SSH 互信
两 pod 间建立免密 SSH 并起 sshd（mpirun 依赖）。脚本 `nccl-bench.sh` 的第 2 步即此逻辑。

### 3.2 单网卡 all_reduce（连通性）
```bash
mpirun --allow-run-as-root -np 2 -H <IPA>:1,<IPB>:1 \
  --mca btl_tcp_if_include eth0 --mca oob_tcp_if_include eth0 \
  -x NCCL_SOCKET_IFNAME=eth0 \
  -x NCCL_IB_HCA=erdma_0 -x NCCL_IB_GID_INDEX=<GID_IDX> \
  -x NCCL_DEBUG=INFO -x LD_LIBRARY_PATH -x PATH \
  /opt/nccl-tests/build/all_reduce_perf -b 8 -e 128M -f 2 -g 1
```
日志出现 `NET/IB : Using [0]erdma_0:1/RoCE` + `Using network IB` 即说明走了 eRDMA。

### 3.3 开启 GDR
先检查日志中的 GDR 状态。若需要测试跨 PCIe 距离的 GDR 路径，可设置：
```bash
-x NCCL_NET_GDR_LEVEL=SYS
```
通过 `via NET/IB/0/GDRDMA`、`GPU Direct RDMA Enabled` 等日志确认 GDR 路径是否启用。
分别保留启用前后的日志，用于比较同一环境下的行为。

---

## 四、双物理网卡（重点）

两块 eRDMA 网卡的 **RoCEv2-IPv4 GID index 可能不同**，而 `NCCL_IB_GID_INDEX` 是全局单值。
测试前分别查询每块网卡的 GID，或使用下面的自动发现方式。

### 4.1 GID 自动发现（解决 GID index 差异）
用 **ADDR_RANGE 按 IP 段自动选 GID**，每块网卡各自匹配自己的 IPv4 RoCEv2 GID：
```bash
-x NCCL_IB_HCA=erdma_0,erdma_1
-x NCCL_IB_GID_INDEX=-1        # 自动
-x NCCL_IB_ADDR_FAMILY=AF_INET
-x NCCL_IB_ROCE_VERSION_NUM=2
-x NCCL_IB_ADDR_RANGE=192.168.4.0/24   # 两块网卡 IPv4 所在网段
```
> 网段：取 `ibv_devinfo` 里 erdma 的 `::ffff:<IPv4>` 所在 /24。脚本会自动探测。

### 4.2 强制两块网卡并行（自定义 graph）
若要测试显式分配到两块网卡的通信通道，可用 [`nccl-graph.xml`](./nccl-graph.xml) 将
**channel 0 分配到 net dev 0（erdma_0）、channel 1 分配到 net dev 0x1（erdma_1）**：
```bash
-x NCCL_GRAPH_FILE=/root/nccl-graph.xml
```
当前 graph 样例包含每节点 8 个 GPU 条目，测试时 GPU 数量需与 graph 匹配。
检查日志中是否同时出现 `via NET/IB/0/GDRDMA`、`via NET/IB/1/GDRDMA` 及两块网卡的 GID，
并核对通道分配；实际设备是否并发传输需结合网卡计数器或 perftest 并发测试确认。

> `nccl-bench.sh` 会复制 graph 文件，并在 `GPUS_PER_NODE=8` 时执行这组测试。

---

## 五、关键调优参数速查

| 参数 | 作用 | 建议值 |
| ------ | ------ | -------- |
| `NCCL_IB_HCA` | 选用哪些 eRDMA 设备 | `erdma_0`（单）/ `erdma_0,erdma_1`（双） |
| `NCCL_IB_GID_INDEX` | RoCE GID 索引 | `-1`（自动，配合 ADDR_RANGE）；或手写每设备的 IPv4 RoCEv2 GID |
| `NCCL_IB_ADDR_RANGE` | 按 IP 段自动选 GID | eRDMA 网卡 IPv4 网段，如 `192.168.4.0/24` |
| `NCCL_IB_ADDR_FAMILY` / `NCCL_IB_ROCE_VERSION_NUM` | 约束 GID 族/版本 | `AF_INET` / `2` |
| `NCCL_NET_GDR_LEVEL` | GDR 阈值 | 测试跨 PCIe 距离的 GDR 路径时可设为 `SYS`，并通过日志验证 |
| `NCCL_SOCKET_IFNAME` | bootstrap/控制面网卡 | `eth0`（pod overlay） |
| `NCCL_GRAPH_FILE` | 导入自定义拓扑 | `/root/nccl-graph.xml`（双网卡并行） |
| OpenMPI | 控制面绑 eth0 | `--mca btl_tcp_if_include eth0 --mca oob_tcp_if_include eth0` |

---

## 六、测试前检查

1. **软件兼容性**：核对 GPU 驱动、CUDA、NCCL 和 nccl-tests 的版本及编译目标是否匹配。
   正式跨节点测试前先运行单进程单 GPU 测试；出现 `Cuda failure 'invalid argument'` 时，检查运行期加载的库和编译目标。
2. **GID index 因设备而异**：分别查询每块网卡的 RoCEv2-IPv4 GID index，或用 `NCCL_IB_GID_INDEX=-1 + NCCL_IB_ADDR_RANGE` 自动选择。
3. **GDR 路径验证**：分别运行默认配置与 `NCCL_NET_GDR_LEVEL=SYS` 配置，并检查 GDR 日志。
   同时核对驱动与用户态 provider 对所用显存注册方式的支持情况。
4. **拓扑核对**：使用 `nvidia-smi topo -m`、`nvidia-smi nvlink -s` 等命令检查 GPU 互联、GPU↔网卡距离与 rail 分配。
   分别测试节点内通信、单网卡跨节点通信和双网卡并发通信，比较各路径的行为。
5. **GPU 配额占满时**：`nccl-pods.yaml` 用 `privileged + NVIDIA_VISIBLE_DEVICES=all` 绕过设备插件直接访问宿主机全部 GPU（压测用）。正式调度请改回申请 `aliyun.com/gpu`。

---

## 文件清单

| 文件 | 用途 |
| ------ | ------ |
| [`nccl-slim/`](./nccl-slim) | 测试镜像 `:nccl-slim` 构建（`Dockerfile` + `assemble.sh`，派生自 `:nccl`） |
| [`Dockerfile`](./Dockerfile) | 完整镜像 `:nccl` 构建（slim 的来源，含 nccl-tests 源码编译） |
| [`perftest-pods.yaml`](./perftest-pods.yaml) | verbs 层 perftest 2-pod |
| [`nccl-pods.yaml`](./nccl-pods.yaml) | NCCL 测试 2-pod（privileged + GPU + erdma） |
| [`nccl-graph.xml`](./nccl-graph.xml) | 双网卡自定义 NCCL 拓扑图 |
| [`nccl-bench.sh`](./nccl-bench.sh) | 一键驱动：SSH 互信 + 单/双网卡三组测试 |
