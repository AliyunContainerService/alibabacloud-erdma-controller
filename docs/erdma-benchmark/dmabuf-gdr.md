# eRDMA + NCCL DMA-BUF 验证方法

本文说明如何检查 GPU 显存导出、eRDMA DMA-BUF MR 注册和 NCCL GDR 通信路径。
各层分别验证，再运行端到端通信测试。

## 一、检查驱动和用户态依赖

```bash
uname -r
modinfo nvidia | grep -E 'version:|license:'
modinfo erdma | grep -E 'version:|filename:'
lsmod | grep -E 'nvidia|erdma'
ibv_devinfo -d erdma_0 -v
```

核对以下能力：

- GPU 驱动支持通过 `cuMemGetHandleForAddressRange` 导出 DMA-BUF fd。
- eRDMA 内核模块实现 DMA-BUF MR 注册。
- 测试进程实际加载的用户态 provider 实现 `reg_dmabuf_mr`。

可以通过模块符号、构建配置和 provider 符号辅助排查，但最终应使用有效显存 fd 执行注册验证。
不能仅根据设备属性或符号是否存在判断整条路径可用。

## 二、验证显存导出与 MR 注册

可使用 Python ctypes 或 C 编写探测程序，分别检查常规显存分配和 VMM 分配路径。

检查顺序：

1. 初始化 CUDA，创建测试上下文并分配显存。
2. 调用 `cuMemGetHandleForAddressRange` 导出 DMA-BUF fd，检查返回码。
3. 为目标 eRDMA 设备创建 protection domain。
4. 使用导出的有效 fd 调用 `ibv_reg_dmabuf_mr`，检查返回值和 errno。
5. 验证结束后释放 MR、fd、显存和上下文。

脚本执行前应检查其设备选择和资源释放逻辑是否适合当前测试环境。
使用 ctypes 时，通过 `ctypes.CDLL("libibverbs.so.1", use_errno=True)` 加载库，以读取有效 errno。

传入无效 fd 的调用只能辅助检查错误路径；完整能力验证需要有效 fd 注册成功。
出现 `CUDA_ERROR_NOT_SUPPORTED` 时，检查显存导出路径与 GPU 驱动能力；
出现 `EOPNOTSUPP` 时，分别检查内核模块和用户态 provider。

## 三、核对宿主机与容器运行库

在宿主机和测试容器内分别检查进程实际加载的 `libibverbs`、eRDMA provider、CUDA 和 NCCL。
用 `ldd` 检查依赖是否完整；不要仅依据镜像标签或宿主机已安装的软件判断容器内能力。

如需挂载候选 provider 做验证，可将宿主机库目录只读挂入测试容器：

```yaml
volumeMounts:
  - name: hostlib64
    mountPath: /hostlib64
    readOnly: true
volumes:
  - name: hostlib64
    hostPath:
      path: /usr/lib64
      type: Directory
```

先核对目标容器的架构、glibc 和 rdma-core ABI，再在一次性测试容器中选择兼容的 provider。
记录测试进程最终解析到的库路径，确保比较的是预期软件组合。

## 四、运行 NCCL 端到端测试

先按 [`README.md`](./README.md) 准备测试 Pod，查询每个设备的 RoCEv2 IPv4 GID。
手动执行 NCCL 测试时，可使用以下环境变量组合：

```bash
export NCCL_DEBUG=INFO
export NCCL_IB_HCA=erdma_0
export NCCL_IB_GID_INDEX=-1
export NCCL_IB_ADDR_FAMILY=AF_INET
export NCCL_IB_ROCE_VERSION_NUM=2
export NCCL_IB_ADDR_RANGE='<ERDMA_IPV4_CIDR>'
```

用相同命令和消息大小分别测试以下配置：

- `NCCL_NET_GDR_LEVEL=LOC`：作为限制 GDR 距离的对照配置，并通过日志确认实际路径。
- `NCCL_NET_GDR_LEVEL=SYS`：测试跨 PCIe 距离的 GDR 路径。

检查 DMA-BUF 可用性、MR 注册、GDRDMA 通道和集合通信是否完成。
通道初始化成功不能代替实际数据传输验证；测试应设置超时，并记录错误发生在哪个阶段。

## 五、隔离节点内与跨节点路径

需要单独测试网络 transport 时，可在测试进程中设置：

```bash
export NCCL_P2P_DISABLE=1
export NCCL_SHM_DISABLE=1
```

分别运行单节点多 rank 和跨节点测试。前者用于隔离部分通信路径，后者验证实际跨节点通信；
不能使用单节点 loopback 的完成状态替代跨节点验证。

配合 eRDMA 设备计数器检查注册、失败和数据传输行为。每次只改变一个变量，
例如 provider、驱动、显存注册方式或 GDR 设置，以便定位差异。
