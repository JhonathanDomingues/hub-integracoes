package resiliencia

import (
	"container/list"
	"sync"
	"time"
)

// Cache é um cache em memória com TTL e limite de itens (descarta o mais antigo).
type Cache struct {
	ttl   time.Duration
	max   int
	agora func() time.Time

	mu    sync.Mutex
	itens map[string]*list.Element
	ordem *list.List
}

type itemCache struct {
	chave  string
	expira time.Time
	valor  any
}

// NovoCache cria o cache. ttl <= 0 ou max <= 0 desligam o cache.
func NovoCache(ttl time.Duration, max int) *Cache {
	return &Cache{ttl: ttl, max: max, agora: time.Now, itens: map[string]*list.Element{}, ordem: list.New()}
}

// ComRelogio troca o relógio (testes).
func (c *Cache) ComRelogio(agora func() time.Time) *Cache {
	c.agora = agora
	return c
}

// Obter devolve o valor e true se existir e não tiver expirado.
func (c *Cache) Obter(chave string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.itens[chave]
	if !ok {
		return nil, false
	}
	item := el.Value.(*itemCache)
	if !c.agora().Before(item.expira) {
		c.ordem.Remove(el)
		delete(c.itens, chave)
		return nil, false
	}
	return item.valor, true
}

// Guardar insere ou substitui um valor.
func (c *Cache) Guardar(chave string, valor any) {
	if c.ttl <= 0 || c.max <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.itens[chave]; ok {
		c.ordem.Remove(el)
		delete(c.itens, chave)
	}
	for c.ordem.Len() >= c.max {
		antigo := c.ordem.Front()
		c.ordem.Remove(antigo)
		delete(c.itens, antigo.Value.(*itemCache).chave)
	}
	c.itens[chave] = c.ordem.PushBack(&itemCache{chave: chave, expira: c.agora().Add(c.ttl), valor: valor})
}
