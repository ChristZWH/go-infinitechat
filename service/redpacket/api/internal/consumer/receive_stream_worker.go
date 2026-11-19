package consumer

import (
	"context"
	"strconv"
	"strings"
	"time"

	"go-infinitechat/service/redpacket/api/internal/svc"
	"go-infinitechat/service/redpacket/api/internal/types/constants"

	red "github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/stores/redis"
)

// StartReceiveStreamWorker 启动 抢包 事件发件箱的消费者。
//
// 抢包 Lua 在 LPOP + HSET 的同时，把领取事件 XADD 进 Redis Stream（原子）。
// 这里 XREADGROUP 消费 → SettleReceive 入账 → XACK。
//
// at-least-once：入账失败不 XACK，消息留在 pending 里，消费组稍后重投；
// 入账本身有幂等检查（同一红包同一用户），重投不会重复加钱。
func StartReceiveStreamWorker(svcCtx *svc.ServiceContext) {
	go func() {
		for {
			// recover 重启：worker goroutine 意外 panic 时不能静默退出，
			// 否则「进程还在、领取事件无人消费、Stream 持续累积被 MAXLEN 裁掉」→ 已领取未入账。
			func() {
				defer func() {
					if r := recover(); r != nil {
						logx.Errorf("领取事件 worker panic，1 秒后重启: %v", r)
					}
				}()
				runReceiveStreamWorker(svcCtx)
			}()
			time.Sleep(time.Second) // panic 或异常退出后重启
		}
	}()
}

func runReceiveStreamWorker(svcCtx *svc.ServiceContext) {
	// 一、准备阶段
	rds := svcCtx.Redis
	stream := constants.ReceiveStreamKey
	group := constants.ReceiveStreamGroup
	consumerId := "worker-1" // 单实例消费；多实例时应按 host 唯一化

	// 1. 阻塞命令（XREADGROUP BLOCK）必须用专用 node，避免占满 公共连接池
	node, err := redis.CreateBlockingNode(rds)
	if err != nil {
		logx.Errorf("创建 Redis 阻塞节点失败: %v", err)
		return
	}
	defer node.Close()

	// 2. 创建消费组：已存在时返回 BUSYGROUP 属正常，其余真实错误要记日志；可以有多个消费者 Group （各 消费者Group 之间相互独立），本项目没有这么做
	// '$' 从 Group 起始位置开始（重启丢消息）；'0' 从头读（SettleReceive 幂等，重放安全）
	_, err = rds.XGroupCreateMkStream(stream, group, "0")
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		logx.Errorf("创建消费组失败: %v", err)
	}

	// 二、循环阶段
	// 死循环，所以需要 go 开启异步 goroutine
	// 死循环——读新消息 → 逐条入账 → 成功 XACK 签收、失败留在 pending 等重投 → 回到读
	for {
		// 1. 读新消息（阻塞最多 5 秒；无新消息返回 red.Nil，属正常）
		// ">" 表示只读新消息；pending 失败消息的兜底见下方; 一次最多读 100 条；false: 读完不自动签收 -> 签收手动 XACK 控制
		newStreams, err := rds.XReadGroup(node, group, consumerId, 100, 5*time.Second, false, stream, ">")
		if err == nil {
			processStreams(svcCtx, rds, stream, group, newStreams)
		} else if err != red.Nil {
			logx.Errorf("XReadGroup(新消息) 失败: %v", err)
		}

		// 2. 重读自己 PEL 里的未确认消息（id "0"，block=0 不阻塞）：
		//    SettleReceive 失败、未 XACK 的消息会留在该消费者的 PEL 里，
		//    这一读把它们重新拉回来处理，实现"重试直到成功"。
		//    go-zero 没有 XAUTOCLAIM/XCLAIM，单消费者用 "0" 重读自己的 PEL 是标准做法。
		pendingStreams, err := rds.XReadGroup(node, group, consumerId, 100, 0, false, stream, "0")
		if err == nil {
			processStreams(svcCtx, rds, stream, group, pendingStreams)
		} else if err != red.Nil {
			logx.Errorf("XReadGroup(pending) 失败: %v", err)
		}
	}
}

// processStreams 逐条处理 Stream 消息：（入账成功 + 领完事件推送成功）才 XACK；任一失败留在 pending 等下一轮重读。
func processStreams(svcCtx *svc.ServiceContext, rds *redis.Redis, stream, group string, streams []red.XStream) {
	for _, s := range streams {
		for _, msg := range s.Messages {
			userId := streamValueToInt64(msg.Values["userId"])
			redPacketId := streamValueToInt64(msg.Values["redPacketId"])
			amount := streamValueToInt64(msg.Values["amount"])

			// 防御损坏事件：关键字段非法（<=0）不入账，直接 XACK 跳过，避免 0 元入账污染账本。
			// 注意：这里不做 DECR pending——抢包 Lua 只在 LPOP 成功时 INCR，而 LPOP 的金额恒 >=1，
			// 能走到这个分支的非法事件只能是外部注入（无对应 INCR），DECR 反而会把计数打到负数。
			if userId <= 0 || redPacketId <= 0 || amount <= 0 {
				logx.Errorf("领取事件字段非法，XACK 跳过: id=%s userId=%d redPacketId=%d amount=%d", msg.ID, userId, redPacketId, amount)
				if _, err := rds.XAck(stream, group, msg.ID); err != nil {
					logx.Errorf("XACK 失败, id=%s: %v", msg.ID, err)
				}
				continue
			}

			if err := handleReceiveEvent(svcCtx, msg.Values, msg.ID); err != nil {
				logx.Errorf("领取事件入账失败, id=%s: %v", msg.ID, err)
				continue
			}

			// 领完事件：本次领取恰好清空金额池（completed=1），推 Kafka 让 CompletedConsumer 落库标记。
			// 也放进 pending 重试闭环：推送失败不 XACK，下轮重读（SettleReceive 幂等跳过，再推一次）。
			if streamValueToInt64(msg.Values["completed"]) == 1 {
				if err := pushCompletedEvent(svcCtx, redPacketId); err != nil {
					logx.Errorf("领完事件推送失败, id=%s: %v", msg.ID, err)
					continue
				}
			}

			if _, err := rds.XAck(stream, group, msg.ID); err != nil {
				logx.Errorf("XACK 失败, id=%s: %v", msg.ID, err)
			}
		}
	}
}

// pushCompletedEvent 推送红包领完事件到 Kafka（CompletedConsumer 消费：状态置已领完 + 清缓存）。
func pushCompletedEvent(svcCtx *svc.ServiceContext, redPacketId int64) error {
	if svcCtx.KafkaPusherManager == nil {
		return nil // 未接 Kafka 时跳过（本地开发）
	}
	return svcCtx.KafkaPusherManager.Push(context.Background(), constants.TopicRedpacketCompleted, map[string]interface{}{
		"redPacketId": redPacketId,
	})
}

func handleReceiveEvent(svcCtx *svc.ServiceContext, values map[string]interface{}, eventID string) error {
	// 领取入账：幂等检查 + 事务（插领取记录 + 加余额 + 写余额流水）；DECR pending 计数在 SettleReceive 内部完成
	return svcCtx.RedPacketService.SettleReceive(
		context.Background(),
		streamValueToInt64(values["userId"]),
		streamValueToInt64(values["redPacketId"]),
		streamValueToInt64(values["amount"]),
		streamValueToInt64(values["receivedTime"]),
		eventID,
	)
}

// streamValueToInt64 Redis Stream 的 field value 都是字符串（Lua XADD 写入的也是字符串）。
func streamValueToInt64(v interface{}) int64 {
	switch val := v.(type) {
	case string:
		n, _ := strconv.ParseInt(val, 10, 64)
		return n
	case int64:
		return val
	case int:
		return int64(val)
	default:
		return 0
	}
}
